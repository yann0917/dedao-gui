package app

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/base64"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/yann0917/dedao-gui/backend/services"
	"github.com/yann0917/dedao-gui/backend/utils"
)

func EbookDetail(enID string) (detail *services.EbookDetail, err error) {
	detail, err = getService().EbookDetail(enID)
	return
}

// EbookCommentList get ebook 评分&书评
// sort like_count
func EbookCommentList(enID, sort string, page, limit int) (list *services.EbookCommentList, err error) {
	list, err = getService().EbookCommentList(enID, sort, page, limit)
	return
}

// EbookShelfAdd 加入书架
func EbookShelfAdd(enIDs []string) (resp *services.EbookShelfAddResp, err error) {
	resp, err = getService().EbookShelfAdd(enIDs)
	return
}

// EbookShelfRemove 移出书架
func EbookShelfRemove(enIDs []string) (resp *services.EbookShelfAddResp, err error) {
	resp, err = getService().EbookShelfRemove(enIDs)
	return
}

// downloadPageCount 单栏模式官方每次请求取 2 页；与官方一致以保持请求形态
const downloadPageCount = 2

func EbookInfo(enID string) (info *services.EbookInfo, err error) {
	token, err1 := getService().EbookReadToken(enID)
	if err1 != nil {
		err = err1
		return
	}

	info, err = getService().EbookInfo(token.Token)
	return
}

func EbookPage(ctx context.Context, enID string, cb ProgressCallback) (info *services.EbookInfo, svgContent utils.SvgContents, err error) {
	token, err1 := getService().EbookReadToken(enID)
	if err1 != nil {
		err = err1
		return
	}

	info, err = getService().EbookInfo(token.Token)
	if err != nil {
		return
	}
	// 按屏幕尺寸下载：参数集取自官方网页端「单栏」模式（JS 常量表 Pe[SINGLE_PAGE]
	// + 真实抓包 1000×900）：width=窗口宽原值、direction 1、margin 90/90/0/100、count 2。
	// 字号用 16（与旧版下载产物及阅读器默认一致，发 20 会让正文偏大）；
	// 整屏页单次负载小、请求形态与官方单栏阅读完全一致；每章按 is_end 翻多批
	bookLayout := services.EbookPageLayout{
		Width:        1000,
		Height:       900,
		FontSize:     16,
		LineHeight:   2,
		FontFamily:   "pingfang",
		Direction:    1,
		Density:      2,
		MarginLeft:   90,
		MarginRight:  90,
		MarginTop:    0,
		MarginBottom: 100,
	}
	bookStart := time.Now()
	fmt.Printf("[ebook] 开始下载：%d 个章节，版式 %dx%d @%dpx（density=%d margin=%d/%d/%d/%d）\n",
		len(info.BookInfo.Orders), bookLayout.Width, bookLayout.Height,
		bookLayout.FontSize, bookLayout.Density,
		bookLayout.MarginLeft, bookLayout.MarginRight,
		bookLayout.MarginTop, bookLayout.MarginBottom)
	// 池大小限制为 1，同一时刻只有一个章节在请求
	wgp := utils.NewWaitGroupPool(1)
	total, curr := len(info.BookInfo.Orders), 0
	var chapterMap sync.Map
	var mu sync.Mutex
	var firstErr error
	var svgList []*utils.SvgContent
	for _, ebookToc := range info.BookInfo.Toc {
		key := ebookToc.Href
		href := strings.Split(ebookToc.Href, "#")
		if len(href) > 1 {
			key = href[0]
		}
		chapterMap.Store(key, ebookToc)
	}
	for i, order := range info.BookInfo.Orders {
		var progress Progress
		progress.Total = total
		curr++
		progress.Current = curr
		if total > 0 {
			progress.Pct = curr * 100 / progress.Total
		}
		value, ok := chapterMap.Load(order.ChapterID)
		if ok {
			progress.Value = value.(utils.EbookToc).Text
			chapterMap.Delete(order.ChapterID)
		}
		application.Get().Event.Emit("ebookDownload", progress)
		emitProgress(cb, progress)
		wgp.Add()
		go func(i int, order services.EbookOrders) {
			defer func() {
				if r := recover(); r != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = fmt.Errorf("goroutine panic: %v", r)
					}
					mu.Unlock()
				}
				wgp.Done()
			}()
			index, count, offset := 0, downloadPageCount, 0
			stats := &downloadStats{}
			pages, err1 := generateEbookPages(enID, order.ChapterID, token.Token, index, count, offset, bookLayout, stats)
			if err1 != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = err1
				}
				mu.Unlock()
				return
			}

			mu.Lock()
			svgList = append(svgList, &utils.SvgContent{
				Contents:   pages,
				ChapterID:  order.ChapterID,
				PathInEpub: order.PathInEpub,
				OrderIndex: i,
			})
			mu.Unlock()
		}(i, order)
	}
	wgp.Wait()
	totalPages := 0
	for _, sc := range svgList {
		totalPages += len(sc.Contents)
	}
	fmt.Printf("[ebook] 全部章节请求完成：%d 章、共 %d 页、耗时 %v\n",
		len(svgList), totalPages, time.Since(bookStart).Round(time.Second))
	if firstErr != nil {
		err = firstErr
		return
	}
	svgContent = svgList
	return
}

// downloadStats 记录单章的 get_pages 请求情况，用于章节级日志与现场排查
type downloadStats struct {
	requests int
}

func generateEbookPages(enid, chapterID, token string, index, count, offset int, layout services.EbookPageLayout, stats *downloadStats) (svgList []string, err error) {
	// Try to load from cache first
	if cachedPages, found := services.LoadFromCache(enid, chapterID, layout); found {
		fmt.Printf("使用缓存内容：%s（%d 页）\n", chapterID, len(cachedPages))
		return cachedPages, nil
	}

	if index == 0 {
		fmt.Printf("下载章节 %s\n", chapterID)
	}
	start := time.Now()
	pageList, err := getService().EbookPagesSized(chapterID, token, index, count, offset, layout)
	if err != nil {
		return
	}
	stats.requests++
	cost := time.Since(start).Round(time.Millisecond)

	// 添加 nil 检查
	if pageList == nil {
		err = fmt.Errorf("章节 %s 返回的页面数据为空", chapterID)
		return
	}

	if pageList.Pages == nil {
		err = fmt.Errorf("章节 %s 的页面列表为空", chapterID)
		return
	}

	if len(pageList.Pages) == 0 {
		fmt.Printf("[get_pages] 章节 %s index=%d 返回 0 页（is_end=%v，耗时 %v）\n", chapterID, index, pageList.IsEnd, cost)
		fmt.Printf("警告: 章节 %s 没有页面内容\n", chapterID)
		return []string{}, nil
	}

	for _, item := range pageList.Pages {
		desContents := DecryptAES(item.Svg)
		// 调试用：保存解密后的原始 XHTML（chapterID 即文件名），方便定位解析/渲染问题
		// 按 enid 建子目录，区分不同书籍的 debug 内容
		// saveDebug(enid, chapterID, desContents)
		svgList = append(svgList, desContents)
	}

	fmt.Printf("[get_pages] 章节 %s index=%d → %d 页 is_end=%v（耗时 %v）\n",
		chapterID, index, len(pageList.Pages), pageList.IsEnd, cost)
	if len(pageList.Pages) < count {
		fmt.Printf("[get_pages] 章节 %s 本批返回页数少于请求数（%d<%d），可能是服务端单次上限，将继续按 is_end 翻页\n",
			chapterID, len(pageList.Pages), count)
	}

	if !pageList.IsEnd {
		index += count
		count = downloadPageCount
		list, err1 := generateEbookPages(enid, chapterID, token, index, count, offset, layout, stats)
		if err1 != nil {
			err = err1
			return
		}

		svgList = append(svgList, list...)
	} else {
		fmt.Printf("章节 %s 下载完成（共 %d 页，%d 次请求）\n", chapterID, len(svgList), stats.requests)
	}

	// Save to cache
	if err := services.SaveToCache(enid, chapterID, layout, svgList); err != nil {
		fmt.Printf("警告: 无法缓存章节 %s: %v\n", chapterID, err)
	} else {
		fmt.Printf("已缓存章节 %s\n", chapterID)
	}

	return
}

// saveDebug 调试用：将解密后的原始内容 保存到 <OutputDir>/debug/<enid> 目录
func saveDebug(enid, chapterID string, content string) {
	dir, err := utils.Mkdir(OutputDir, "debug", enid)
	if err != nil {
		return
	}
	filePath := filepath.Join(dir, chapterID)
	if err := os.WriteFile(filePath, []byte(content), 0644); err != nil {
		fmt.Printf("警告: 保存调试内容 失败 %s: %v\n", filePath, err)
	}
}

// PKCS7Unpad 实现PKCS7去填充
func PKCS7Unpad(data []byte) []byte {
	length := len(data)
	if length == 0 {
		return data
	}
	unpadding := int(data[length-1])
	if unpadding == 0 || unpadding > length {
		return data
	}
	return data[:(length - unpadding)]
}

// DecryptAES 实现AES - CBC解密
func DecryptAES(contents string) string {
	ciphertext, err := base64.StdEncoding.DecodeString(contents)
	if err != nil {
		fmt.Println("Base64解码错误:", err)
		return ""
	}

	key := []byte("3e4r06tjkpjcevlbslr3d96gdb5ahbmo")
	iv := []byte("6fd89a1b3a7f48fb")

	block, err := aes.NewCipher(key)
	if err != nil {
		return ""
	}

	blockSize := block.BlockSize()
	// CryptBlocks 要求密文长度必须是 block 大小的整数倍，否则会 panic
	if len(ciphertext) == 0 || len(ciphertext)%blockSize != 0 {
		return ""
	}
	mode := cipher.NewCBCDecrypter(block, iv[:blockSize])
	plaintext := make([]byte, len(ciphertext))
	mode.CryptBlocks(plaintext, ciphertext)

	plaintext = PKCS7Unpad(plaintext)
	return string(plaintext)
}
