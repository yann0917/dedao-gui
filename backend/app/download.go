package app

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	jsoniter "github.com/json-iterator/go"
	"github.com/wailsapp/wails/v3/pkg/application"
	"github.com/yann0917/dedao-gui/backend/downloader"
	"github.com/yann0917/dedao-gui/backend/services"
	"github.com/yann0917/dedao-gui/backend/utils"
)

var OutputDir = ""

// ProgressCallback 下载过程进度回调。
// 用于把下载器内部循环的细粒度进度（当前/总数/百分比/文件名）
// 透传给上层任务管理器，从而写回 DB 与前端 DownloadTaskPanel。
// 可空；为 nil 时调用方直接忽略。
type ProgressCallback func(total, current, pct int, name string)

// emitProgress 以 nil-safe 的方式调用进度回调。
func emitProgress(cb ProgressCallback, p Progress) {
	if cb != nil {
		cb(p.Total, p.Current, p.Pct, p.Value)
	}
}

type CourseDownload struct {
	Ctx          context.Context
	DownloadType int              // 1:mp3及元数据, 2:PDF文档, 3:markdown文档, 4:仅元数据
	ID           int              // 课程 id
	AID          int              // 文章 id
	EnId         string           // 课程 enid
	Force        bool             // 强制重新下载音频，忽略已有文件
	ProgressCB   ProgressCallback // 可空；下载任务管理器注入以接收实时进度
}

type OdobDownload struct {
	Ctx          context.Context
	DownloadType int // 1:mp3及元数据, 2:PDF文档, 3:markdown文档, 4:仅元数据
	ID           int
	Data         *services.Course
	Force        bool             // 强制重新下载音频，忽略已有文件
	ProgressCB   ProgressCallback // 可空；下载任务管理器注入以接收实时进度
}

type EBookDownload struct {
	Ctx          context.Context
	DownloadType int // 1:html, 2:PDF文档, 3:epub
	ID           int
	EnID         string
	ProgressCB   ProgressCallback // 可空；下载任务管理器注入以接收实时进度
}

type Progress struct {
	Total   int    `json:"total"`
	Current int    `json:"current"`
	Pct     int    `json:"pct"`
	Value   string `json:"value"`
	ID      int    `json:"id"` // 课程 id
}

func SetOutputDir(dir string) {
	OutputDir = dir
}

func checkCanceled(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
		return nil
	}
}

func (d *CourseDownload) Download() error {
	if err := checkCanceled(d.Ctx); err != nil {
		return err
	}
	course, err := getService().CourseInfo(d.EnId)
	if err != nil {
		return err
	}
	count := course.ClassInfo.CurrentArticleCount
	if count == 0 {
		count = course.ClassInfo.FormalArticleCount
	}
	// Fallback to ensure we at least try to fetch one page
	if count == 0 {
		count = 100
	}

	articles, err := ArticleListAllByInfo(d.EnId, count, "")
	if err != nil {
		return err
	}

	switch d.DownloadType {
	case 1: // mp3
		downloadData := extractDownloadData(course, articles, d.AID)
		errs := make([]error, 0)

		path, err := utils.Mkdir(OutputDir, utils.FileName(course.ClassInfo.Name, ""), "MP3")
		if err != nil {
			return err
		}

		progressName := course.ClassInfo.Enid
		if progressName == "" {
			progressName = utils.FileName(course.ClassInfo.Name, "")
		}
		progress, err := downloader.NewProgressStore(filepath.Dir(path), progressName)
		if err != nil {
			return err
		}
		for i := range downloadData.Data {
			downloadData.Data[i].Ctx = d.Ctx
			downloadData.Data[i].Progress = progress
			downloadData.Data[i].Force = d.Force
		}

		completed, skipped, failed := 0, 0, 0
		total, curr := len(downloadData.Data), 0
		for _, datum := range downloadData.Data {
			if err := checkCanceled(d.Ctx); err != nil {
				return err
			}
			var progress Progress
			progress.ID = d.ID
			progress.Total = total
			curr++
			progress.Current = curr
			if total > 0 {
				progress.Pct = curr * 100 / progress.Total
			}
			progress.Value = datum.Title
			application.Get().Event.Emit("courseDownload", progress)
			emitProgress(d.ProgressCB, progress)
			if !datum.IsCanDL {
				continue
			}
			stream := datum.Enid
			wasSkipped, err := downloader.Download(datum, stream, path)
			if err != nil {
				failed++
				errs = append(errs, err)
				continue
			}
			if wasSkipped {
				skipped++
			} else {
				completed++
			}
		}
		album, tracks := courseMetadata(course, articles, d.AID)
		if err := exportAudioMetadata(d.Ctx, path, album, tracks); err != nil {
			errs = append(errs, err)
		}
		if len(errs) > 0 {
			return fmt.Errorf("有 %d 个内容下载失败（完成 %d，跳过 %d），首个错误: %w", failed, completed, skipped, errs[0])
		}
	case DownloadMetadata:
		path, err := utils.Mkdir(OutputDir, utils.FileName(course.ClassInfo.Name, ""), "MP3")
		if err != nil {
			return err
		}
		album, tracks := courseMetadata(course, articles, d.AID)
		return exportAudioMetadata(d.Ctx, path, album, tracks)
	case 2:
		if err := checkCanceled(d.Ctx); err != nil {
			return err
		}
		// 下载 PDF
		downloadData := extractDownloadData(course, articles, d.AID)

		path, err := utils.Mkdir(OutputDir, utils.FileName(course.ClassInfo.Name, ""), "PDF")
		if err != nil {
			return err
		}
		return DownloadPdfCourse(downloadData.Data, path, d.Ctx, d.ProgressCB)

	case 3:
		if err := checkCanceled(d.Ctx); err != nil {
			return err
		}
		// 下载 Markdown
		path, err := utils.Mkdir(OutputDir, utils.FileName(course.ClassInfo.Name, ""), "MD")
		if err != nil {
			return err
		}
		return DownloadMarkdown(articles, d.AID, path, d.Ctx, d.ProgressCB)
	}
	return nil

}

func (d *OdobDownload) Download() error {
	if err := checkCanceled(d.Ctx); err != nil {
		return err
	}
	if d.Data == nil {
		return fmt.Errorf("缺少听书下载数据")
	}
	fileName := "每天听本书"
	switch d.DownloadType {
	case 1:
		downloadData := downloader.Data{
			Title: fileName,
		}
		downloadData.Type = "audio"
		data, err := extOdobDownloadData(d.Data)
		if err != nil {
			return err
		}
		downloadData.Data = data
		errors := make([]error, 0)
		path, err := odobAudioDir(OutputDir, d.Data)
		if err != nil {
			return err
		}

		progressName := d.Data.Enid
		if progressName == "" {
			progressName = utils.FileName(d.Data.Title, "")
		}
		progressStore, err := downloader.NewProgressStore(filepath.Dir(path), progressName)
		if err != nil {
			return err
		}
		for i := range downloadData.Data {
			downloadData.Data[i].Ctx = d.Ctx
			downloadData.Data[i].Progress = progressStore
			downloadData.Data[i].Force = d.Force
		}

		completed, skipped, failed := 0, 0, 0
		total, curr := len(downloadData.Data), 0
		for _, datum := range downloadData.Data {
			if err := checkCanceled(d.Ctx); err != nil {
				return err
			}
			var progress Progress
			progress.ID = d.ID
			progress.Total = total
			curr++
			progress.Current = curr
			if total > 0 {
				progress.Pct = curr * 100 / progress.Total
			}
			progress.Value = datum.Title + ".mp3"
			application.Get().Event.Emit("odobDownload", progress)
			emitProgress(d.ProgressCB, progress)
			if !datum.IsCanDL {
				continue
			}
			stream := datum.Enid
			wasSkipped, err := downloader.Download(datum, stream, path)
			if err != nil {
				failed++
				errors = append(errors, err)
				continue
			}
			if wasSkipped {
				skipped++
			} else {
				completed++
			}
		}
		album, tracks := odobMetadata(d.Data)
		if err := exportAudioMetadata(d.Ctx, path, album, tracks); err != nil {
			errors = append(errors, err)
		}
		if len(errors) > 0 {
			return fmt.Errorf("有 %d 个内容下载失败（完成 %d，跳过 %d），首个错误: %w", failed, completed, skipped, errors[0])
		}
	case DownloadMetadata:
		path, err := odobAudioDir(OutputDir, d.Data)
		if err != nil {
			return err
		}
		album, tracks := odobMetadata(d.Data)
		return exportAudioMetadata(d.Ctx, path, album, tracks)
	case 2:
		if err := checkCanceled(d.Ctx); err != nil {
			return err
		}
		path, err := utils.Mkdir(OutputDir, utils.FileName(fileName, ""), "PDF")
		if err != nil {
			return err
		}
		aliasID := d.Data.AudioDetail.AliasID
		detail, err := OdobArticleDetail(aliasID)
		if err != nil {
			return err
		}

		var content []services.Content
		err = jsoniter.UnmarshalFromString(detail.Content, &content)
		if err != nil {
			return err
		}
		res := ContentsToMarkdown(content)
		var progress Progress
		progress.ID = d.ID
		progress.Total = 100
		progress.Current = 100
		progress.Pct = 100 * 100 / progress.Total
		progress.Value = d.Data.Title + ".pdf"
		application.Get().Event.Emit("odobDownload", progress)
		emitProgress(d.ProgressCB, progress)
		return utils.Md2Pdf(path, d.Data.Title, []byte(res))
	case 3:
		if err := checkCanceled(d.Ctx); err != nil {
			return err
		}
		// 下载 Markdown
		path, err := utils.Mkdir(OutputDir, utils.FileName(fileName, ""), "MD")
		if err != nil {
			return err
		}
		var progress Progress
		progress.ID = d.ID
		progress.Total = 100
		progress.Current = 100
		progress.Pct = 100 * 100 / progress.Total
		progress.Value = d.Data.Title + ".md"
		application.Get().Event.Emit("odobDownload", progress)
		emitProgress(d.ProgressCB, progress)
		if err := DownloadOdobMarkdown(d.Data, path, d.Ctx); err != nil {
			return err
		}
	}
	return nil
}

// 电子书下载开关：get_pages 风控为按请求次数零容忍，v1.3.7 实测 2~3 个请求即触发封号
// （降频 + 随机延迟无效，且连累同账号网页端阅读），风控尺度放开前保持 false
const ebookDownloadEnabled = false

func (d *EBookDownload) Download() error {
	if !ebookDownloadEnabled {
		return fmt.Errorf("电子书下载已停用（账号风控保护，实测降频无法避免封号），请在 dedao-dl Web 端使用在线阅读")
	}
	if err := checkCanceled(d.Ctx); err != nil {
		return err
	}
	detail, err := EbookDetail(d.EnID)
	if err != nil {
		return err
	}

	title := strconv.Itoa(d.ID) + "_"
	if detail.Title != "" {
		title += detail.Title
	} else if detail.OperatingTitle != "" {
		title += detail.OperatingTitle
	}

	title += "_" + detail.BookAuthor
	if err = checkCanceled(d.Ctx); err != nil {
		return err
	}
	info, svgContent, err := EbookPage(d.Ctx, detail.Enid, d.ProgressCB)
	if err != nil {
		return err
	}
	sort.Sort(svgContent)

	dType := map[int]string{
		1: "HTML",
		2: "PDF",
		3: "EPUB",
	}
	var progress Progress
	progress.Pct = 100
	progress.Value = "正在生成" + dType[d.DownloadType] + "文件"
	application.Get().Event.Emit("ebookDownload", progress)
	emitProgress(d.ProgressCB, progress)
	switch d.DownloadType {
	case 1:
		if err = checkCanceled(d.Ctx); err != nil {
			return err
		}
		if err = utils.Svg2Html(OutputDir, title, svgContent, info.BookInfo.Toc); err != nil {
			return err
		}

	case 2:
		if err = checkCanceled(d.Ctx); err != nil {
			return err
		}
		if err = utils.Svg2Pdf(OutputDir, title, svgContent, info.BookInfo.Toc); err != nil {
			return err
		}

	case 3:
		if err = checkCanceled(d.Ctx); err != nil {
			return err
		}
		var opts utils.EpubOptions
		opts.Title = title
		opts.Author = detail.BookAuthor
		opts.Description = detail.BookIntro
		opts.Toc = info.BookInfo.Toc

		if err = utils.Svg2Epub(OutputDir, title, svgContent, opts); err != nil {
			return err
		}
	}

	// 各格式成功生成后清掉本书的页面缓存：内容已写入输出文件，留着只占磁盘。
	// 失败路径在 switch 内已 return err，走到这里即成功
	if d.DownloadType >= 1 && d.DownloadType <= 3 {
		if clearErr := services.ClearBookCache(detail.Enid); clearErr != nil {
			fmt.Printf("Warning: Failed to clear book cache: %v\n", clearErr)
		}
	}

	return nil
}

// 生成下载数据
func extractDownloadData(course *services.CourseInfo, articles *services.ArticleList, aid int) downloader.Data {

	downloadData := downloader.Data{
		Title: course.ClassInfo.Name,
	}

	if course.HasAudio() {
		downloadData.Type = "audio"
		downloadData.Data = extractCourseDownloadData(articles, aid)
	}

	return downloadData
}

// 生成课程下载数据
func extractCourseDownloadData(articles *services.ArticleList, aid int) []downloader.Datum {
	data := downloader.EmptyData

	audioData := make([]*downloader.Datum, 0)
	for _, article := range articles.List {
		if aid > 0 && article.ID != aid {
			continue
		}
		if article.Audio == nil {
			continue
		}

		if article.Audio.Mp3PlayURL != "" && len(article.AudioAliasIds) > 0 {
			var urls []downloader.URL
			key := article.Enid
			streams := map[string]downloader.Stream{
				key: {
					URLs:    urls,
					Size:    article.Audio.Size,
					Quality: key,
				},
			}
			isCanDL := true
			if len(article.Audio.AliasID) == 0 {
				isCanDL = false
			}
			datum := &downloader.Datum{
				ID:        article.ID,
				Enid:      article.Enid,
				ClassEnid: article.ClassEnid,
				ClassID:   article.ClassID,
				Title:     article.Title,
				IsCanDL:   isCanDL,
				M3U8URL:   article.Audio.Mp3PlayURL,
				OrderNum:  article.OrderNum,
				Streams:   streams,
				Type:      "audio",
				Duration:  article.Audio.Duration,
			}

			audioData = append(audioData, datum)
		}

	}

	for _, d := range audioData {
		data = append(data, *d)
	}
	return data
}

// extOdobDownloadData 生成 AudioBook 下载数据
func extOdobDownloadData(info *services.Course) ([]downloader.Datum, error) {
	data := downloader.EmptyData

	audioData := make([]*downloader.Datum, 0)
	aliasID := info.AudioDetail.AliasID

	var urls []downloader.URL
	key := info.Enid
	streams := map[string]downloader.Stream{
		key: {
			URLs:    urls,
			Size:    info.AudioDetail.Size,
			Quality: key,
		},
	}
	isCanDL := true
	if !info.HasPlayAuth {
		isCanDL = false
	}
	detail, err := getService().AudioDetailAlias(aliasID)
	if err != nil {
		return nil, err
	}
	audioDuration := info.AudioDetail.Duration
	if audioDuration == 0 {
		audioDuration = detail.Duration
	}
	datum := &downloader.Datum{
		ID:       info.ID,
		Enid:     info.Enid,
		ClassID:  info.ClassID,
		Title:    info.Title,
		IsCanDL:  isCanDL,
		M3U8URL:  detail.Mp3PlayURL,
		Streams:  streams,
		Type:     "audio",
		Duration: audioDuration,
	}

	audioData = append(audioData, datum)

	for _, d := range audioData {
		data = append(data, *d)
	}
	return data, nil
}

func ContentsToMarkdown(contents []services.Content) (res string) {
	for _, content := range contents {
		switch content.Type {
		case "audio":
			title := strings.TrimRight(content.Title, ".mp3")
			res += getMdHeader(1) + title + "\r\n\r\n"
		case "header":
			content.Text = strings.Trim(content.Text, " ")
			if len(content.Text) > 0 {
				res += getMdHeader(content.Level) + content.Text + "\r\n\r\n"
			}
		case "blockquote":
			texts := strings.Split(content.Text, "\n")
			for _, text := range texts {
				res += "> " + text + "\r\n"
				res += "> \r\n"
			}
			res = strings.TrimRight(res, "> \r\n")
			res += "\r\n\r\n"
		case "paragraph":
			resP, err := paragraphToMarkDown(content.Contents)
			if err != nil {
				return
			}
			res += resP
		case "list":
			resL, err := listToMarkdown(content.Contents)
			if err != nil {
				return
			}
			res += resL
		case "elite": // 划重点
			temp := strings.ReplaceAll(content.Text, "\n", "\r\n\r\n")
			res += getMdHeader(2) + "划重点\r\n\r\n" + temp + "\r\n\r\n"

		case "image":
			res += "![" + content.URL + "](" + content.URL + ")" + "\r\n\r\n"
		case "label-group":
			res += getMdHeader(2) + "`" + content.Text + "`" + "\r\n\r\n"
		}
	}

	res += "---\r\n"
	return
}

func paragraphToMarkDown(content interface{}) (res string, err error) {
	tmpJson, err := jsoniter.Marshal(content)
	if err != nil {
		return
	}
	cont := services.Contents{}
	err = jsoniter.Unmarshal(tmpJson, &cont)
	if err != nil {
		return
	}
	for _, item := range cont {
		subContent := strings.Trim(item.Text.Content, " ")
		switch item.Type {
		case "text":
			if item.Text.Bold {
				res += " **" + subContent + "** "
			} else if item.Text.Highlight {
				res += " *" + subContent + "* "
			} else {
				res += subContent
			}
		}
	}
	res = strings.Trim(res, " ")
	res = strings.Trim(res, "\r\n")
	res += "\r\n\r\n"
	return
}

func listToMarkdown(content interface{}) (res string, err error) {
	tmpJson, err := jsoniter.Marshal(content)
	if err != nil {
		return
	}
	var cont []services.Contents
	err = jsoniter.Unmarshal(tmpJson, &cont)
	if err != nil {
		return
	}

	for _, item := range cont {
		for _, item := range item {
			subContent := strings.Trim(item.Text.Content, " ")
			switch item.Type {
			case "text":
				if item.Text.Bold {
					res += "* **" + subContent + "** "
				} else if item.Text.Highlight {
					res += "* *" + subContent + "* "
				} else {
					res += "* " + subContent
				}
			}
		}
		res += "\r\n\r\n"
	}
	return
}

func articleCommentsToMarkdown(contents []services.Comment) (res string) {
	res = getMdHeader(2) + "热门留言\r\n\r\n"
	for _, content := range contents {
		res += content.NotesOwner.Name + "：" + content.Note + "\r\n\r\n"
		if content.CommentReply != "" {
			res += "> " + content.CommentReplyUser.Name + "(" + content.CommentReplyUser.Role + ") 回复：" + content.CommentReply + "\r\n\r\n"
		}
	}
	res += "---\r\n"
	return
}

func getMdHeader(level int) string {
	heads := map[int]string{
		1: "# ",
		2: "## ",
		3: "### ",
		4: "#### ",
		5: "##### ",
		6: "###### ",
	}
	if s, ok := heads[level]; ok {
		return s
	}
	return ""
}

func DownloadPdfCourse(list []downloader.Datum, path string, ctx context.Context, cb ProgressCallback) error {
	name, fileName := "", ""

	total, curr := len(list), 0
	for _, v := range list {
		if err := checkCanceled(ctx); err != nil {
			return err
		}
		var progress Progress
		progress.ID = v.ID
		progress.Total = total
		curr++
		progress.Current = curr
		if total > 0 {
			progress.Pct = curr * 100 / progress.Total
		}
		progress.Value = v.Title
		application.Get().Event.Emit("courseDownload", progress)
		emitProgress(cb, progress)
		detail, err := ArticleDetail(v.Enid)
		if err != nil {
			fmt.Println(err.Error())
			return err
		}

		var content []services.Content
		err = jsoniter.UnmarshalFromString(detail.Content, &content)
		if err != nil {
			return err
		}

		name = utils.FileName(v.Title, "pdf")
		name = fmt.Sprintf("%03d.%s", v.OrderNum, name)
		fileName = filepath.Join(path, name)
		_, exist, err := utils.FileSize(fileName)
		if err != nil {
			return err
		}

		if exist {
			continue
		}

		res := ContentsToMarkdown(content)

		err = utils.Md2Pdf(path, name, []byte(res))
		if err != nil {
			return err
		}
	}
	return nil
}

func DownloadMarkdown(list *services.ArticleList, aid int, path string, ctx context.Context, cb ProgressCallback) error {
	total, curr := len(list.List), 0
	for _, v := range list.List {
		if err := checkCanceled(ctx); err != nil {
			return err
		}
		var progress Progress
		progress.ID = aid
		progress.Total = total
		curr++
		progress.Current = curr
		if total > 0 {
			progress.Pct = curr * 100 / progress.Total
		}
		progress.Value = v.Title
		application.Get().Event.Emit("courseDownload", progress)
		emitProgress(cb, progress)

		if aid > 0 && v.ID != aid {
			continue
		}
		detail, err := ArticleDetail(v.Enid)
		if err != nil {
			return err
		}

		var content []services.Content
		err = jsoniter.UnmarshalFromString(detail.Content, &content)
		if err != nil {
			return err
		}

		name := utils.FileName(v.Title, "md")
		name = fmt.Sprintf("%03d.%s", v.OrderNum, name)
		fileName := filepath.Join(path, name)
		_, exist, err := utils.FileSize(fileName)

		if err != nil {
			return err
		}

		if exist {
			return nil
		}

		res := ContentsToMarkdown(content)
		// 添加留言
		commentList, err := ArticleCommentList(v.Enid, "like", 1, 20, 65)
		if err == nil {
			res += articleCommentsToMarkdown(commentList.List)
		}

		f, err := os.OpenFile(fileName, os.O_CREATE|os.O_WRONLY, 0644)
		if err != nil {
			return err
		}
		_, err = f.WriteString(res)
		if err != nil {
			return err
		}
		if err = f.Close(); err != nil {
			if err != nil {
				return err
			}
		}
	}
	return nil

}

func DownloadOdobMarkdown(info *services.Course, path string, ctx context.Context) error {
	if err := checkCanceled(ctx); err != nil {
		return err
	}
	aliasID := info.AudioDetail.AliasID
	detail, err := OdobArticleDetail(aliasID)
	if err != nil {
		return err
	}

	var content []services.Content
	err = jsoniter.UnmarshalFromString(detail.Content, &content)
	if err != nil {
		return err
	}

	name := utils.FileName(info.Title, "md")
	fileName := filepath.Join(path, name)
	_, exist, err := utils.FileSize(fileName)

	if err != nil {
		return err
	}

	if exist {
		return nil
	}

	res := ContentsToMarkdown(content)
	if err = checkCanceled(ctx); err != nil {
		return err
	}

	f, err := os.OpenFile(fileName, os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(res)
	if err != nil {
		return err
	}
	if err = f.Close(); err != nil {
		if err != nil {
			return err
		}
	}

	return nil

}
