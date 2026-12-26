package services

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"sync"
	"time"

	"github.com/yann0917/dedao-gui/backend/utils"
)

// 重试次数、初始退避与冷却时间用变量以便测试注入更短的时间
var (
	maxRetries     = 3
	initialBackoff = 3 * time.Second
	// 触发反爬虫后的冷却时间（秒）
	cooldownTime = 60
)

const (
	retryDelay = 1 * time.Second
	// 缓存前缀
	ebookPageCachePrefix = "ebook:page:"
	// 缓存过期时间：24小时
	ebookPageCacheTTL = 24 * time.Hour
	// 请求间隔时间范围（秒）
	minRequestInterval = 1
	maxRequestInterval = 3
	// 最大连续失败次数，超过此数认为触发了反爬虫
	maxConsecutiveFailures = 3
	// 全局请求令牌桶大小：1 表示不做开局突发，恒定按速率逐个放行
	tokenBucketSize = 1
	// 令牌产生速率（个/秒）：0.2 = 每 5 秒最多 1 个 get_pages 请求。
	tokenRefillRate = 0.2
	// 每次放行叠加的随机延迟范围 [requestDelayMin, requestDelayMax)：
	// 相邻请求间隔 = 基础间隔 ± 两次延迟之差，约 3.3~6.7 秒且不可预测，避免固定节奏触发风控
	requestDelayMin = 300 * time.Millisecond
	requestDelayMax = 2 * time.Second
)

// requestLimiter 请求限流器
type requestLimiter struct {
	tokens         int           // 当前可用令牌数；为负表示已预支（排队等待）的个数
	maxTokens      int           // 最大令牌数
	refillRate     float64       // 令牌填充速率（个/秒）
	lastRefillTime time.Time     // 上次填充时间
	delayMin       time.Duration // 每次放行叠加的随机延迟下界
	delayMax       time.Duration // 每次放行叠加的随机延迟上界（不含）
	mutex          sync.Mutex    // 互斥锁
}

// newRequestLimiter 创建生产配置的请求限流器（含随机延迟）
func newRequestLimiter(maxTokens int, refillRate float64) *requestLimiter {
	return newRequestLimiterWithDelay(maxTokens, refillRate, requestDelayMin, requestDelayMax)
}

// newRequestLimiterWithDelay 创建指定随机延迟范围的请求限流器；测试传 0, 0 可跳过延迟
func newRequestLimiterWithDelay(maxTokens int, refillRate float64, delayMin, delayMax time.Duration) *requestLimiter {
	return &requestLimiter{
		tokens:         maxTokens,
		maxTokens:      maxTokens,
		refillRate:     refillRate,
		lastRefillTime: time.Now(),
		delayMin:       delayMin,
		delayMax:       delayMax,
	}
}

// getToken 获取一个请求令牌；桶空时预支一个令牌，返回调用方需要等待的时长
func (r *requestLimiter) getToken() time.Duration {
	r.mutex.Lock()
	defer r.mutex.Unlock()

	// 计算从上次填充到现在应该填充的令牌数
	now := time.Now()
	elapsedTime := now.Sub(r.lastRefillTime).Seconds()
	newTokens := int(elapsedTime * r.refillRate)

	if r.tokens+newTokens >= r.maxTokens {
		// 桶满：丢弃零头
		r.tokens = r.maxTokens
		r.lastRefillTime = now
	} else if newTokens > 0 {
		r.tokens += newTokens
		// 只推进已折算成整数令牌的那段时间，保留不足一个令牌的零头
		r.lastRefillTime = r.lastRefillTime.Add(time.Duration(float64(newTokens) / r.refillRate * float64(time.Second)))
	}

	// 不管桶里有没有令牌都先扣一个：扣成负数表示已预支，后到者排在更后面
	r.tokens--
	// 在令牌桶节奏之上叠加随机延迟，使请求间隔落在 [delayMin, delayMax) 且不可预测
	jitter := r.delayMin
	if r.delayMax > r.delayMin {
		jitter += time.Duration(rand.Float64() * float64(r.delayMax-r.delayMin))
	}

	// 已预支：第 n 个预支者要等到第 n 个新令牌产生的时刻
	if r.tokens < 0 {
		due := r.lastRefillTime.Add(time.Duration(float64(-r.tokens) / r.refillRate * float64(time.Second)))
		return due.Sub(now) + jitter
	}

	return jitter
}

// 全局请求控制相关变量
var (
	lastRequestTime     time.Time
	consecutiveFailures int
	antispiderCooldown  bool
	antispiderMutex     sync.Mutex

	// 全局请求限流器
	globalLimiter = newRequestLimiter(tokenBucketSize, tokenRefillRate)
)

// 全局请求控制：检查是否需要等待并设置等待时间
func waitForNextRequest() {
	antispiderMutex.Lock()

	// 如果在冷却期，检查是否已经过了冷却时间
	if antispiderCooldown {
		if time.Since(lastRequestTime) > time.Duration(cooldownTime)*time.Second {
			antispiderCooldown = false
			consecutiveFailures = 0
			antispiderMutex.Unlock()
		} else {
			// 仍在冷却期，需要额外等待
			waitTime := time.Duration(cooldownTime)*time.Second - time.Since(lastRequestTime)
			antispiderMutex.Unlock()
			fmt.Printf("处于反爬虫冷却期，等待 %.1f 秒...\n", waitTime.Seconds())
			time.Sleep(waitTime)
			// 冷却已结束，先清除标记再去拿令牌：
			// 若带着标记睡醒直接放行，这批请求会绕过令牌桶集中发出，
			// 而它们更新 lastRequestTime 后，后续进入者又会被重新判入冷却
			antispiderMutex.Lock()
			antispiderCooldown = false
			consecutiveFailures = 0
			antispiderMutex.Unlock()
		}
	} else {
		antispiderMutex.Unlock()
	}

	// 从令牌桶获取令牌，可能会有等待时间
	waitTime := globalLimiter.getToken()
	if waitTime > 0 {
		time.Sleep(waitTime)
	}

	// 更新最后请求时间
	antispiderMutex.Lock()
	lastRequestTime = time.Now()
	antispiderMutex.Unlock()
}

// 记录请求失败
func recordRequestFailure(err error) {
	antispiderMutex.Lock()
	defer antispiderMutex.Unlock()

	// 账号/权限类业务错误（如 user no legal）靠重试和冷却都无法恢复，不计入连续失败
	var be *BusinessError
	if errors.As(err, &be) {
		return
	}

	// HTTP 403/429 视为触发了反爬/限流，直接进入冷却期
	var se *HTTPStatusError
	if errors.As(err, &se) && se.antiSpider() {
		fmt.Println("检测到可能的反爬虫限制，进入冷却期")
		consecutiveFailures = maxConsecutiveFailures
		antispiderCooldown = true
		lastRequestTime = time.Now()
		return
	}

	// 其余错误（传输失败、解析失败、页面数据为空等）累计连续失败次数
	consecutiveFailures++

	// 如果连续失败次数超过阈值，启动冷却期
	if consecutiveFailures >= maxConsecutiveFailures {
		fmt.Printf("连续请求失败 %d 次，可能触发了反爬虫机制，进入冷却期\n", consecutiveFailures)
		antispiderCooldown = true
		lastRequestTime = time.Now()
	}
}

// 记录请求成功
func recordRequestSuccess() {
	antispiderMutex.Lock()
	defer antispiderMutex.Unlock()

	// 重置连续失败计数
	consecutiveFailures = 0
}

// 使用 BadgerDB 实现缓存相关函数
// 缓存键带版式尺寸：不同布局的分页结果不同，换版式后旧键自然过期（TTL 24h），不会混用
func getEbookPageCacheKey(enid, chapterID string, layout EbookPageLayout) string {
	l := layout.withDefaults()
	return fmt.Sprintf("%s%s:%s:%dx%d@f%d", ebookPageCachePrefix, enid, chapterID, l.Width, l.Height, l.FontSize)
}

// LoadFromCache 从缓存加载页面数据
func LoadFromCache(enid, chapterID string, layout EbookPageLayout) ([]string, bool) {
	// 获取 BadgerDB 实例
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return nil, false
	}

	var pages []string
	cacheKey := getEbookPageCacheKey(enid, chapterID, layout)

	err = db.Get(cacheKey, &pages)
	if err != nil {
		return nil, false
	}

	return pages, true
}

// SaveToCache 保存页面数据到缓存
func SaveToCache(enid, chapterID string, layout EbookPageLayout, pages []string) error {
	// 获取 BadgerDB 实例
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return err
	}

	cacheKey := getEbookPageCacheKey(enid, chapterID, layout)
	return db.SetWithTTL(cacheKey, pages, ebookPageCacheTTL)
}

// ClearBookCache 清除指定电子书的所有缓存
func ClearBookCache(enid string) error {
	// 获取 BadgerDB 实例
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return err
	}

	prefix := fmt.Sprintf("%s%s:", ebookPageCachePrefix, enid)
	return db.DeleteWithPrefix(prefix)
}

// ClearAllCache 清除所有电子书缓存
func ClearAllCache() error {
	// 获取 BadgerDB 实例
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return err
	}

	return db.DeleteWithPrefix(ebookPageCachePrefix)
}

func withRetry[T any](operation func() (T, error), chapterID string) (result T, err error) {
	backoff := initialBackoff
	var zero T

	for i := 0; i < maxRetries; i++ {
		result, err = operation()
		if err == nil {
			return result, nil
		}

		// 重试无法恢复的错误（账号无权访问、HTTP 400/401/403/404/496）直接返回
		if isPermanentError(err) {
			hintAccountError(err)
			fmt.Printf("章节 %s 请求失败（重试无法恢复，不再重试）: %v\n", chapterID, err)
			return zero, fmt.Errorf("获取章节 %s 失败: %w", chapterID, err)
		}

		// 打印详细错误信息
		fmt.Printf("\n尝试 %d/%d 失败，章节 %s:\n", i+1, maxRetries, chapterID)
		fmt.Printf("错误: %v\n", err)

		if i < maxRetries-1 {
			// 429 限流使用更长的退避时间
			if isRateLimited(err) {
				backoff = backoff * 3 // 更激进的退避
				fmt.Printf("检测到限流（429），使用更长的等待时间\n")
			}

			fmt.Printf("将在 %v 后重试...\n", backoff)
			time.Sleep(backoff)

			// 指数退避策略
			backoff = backoff * 2
		} else {
			fmt.Printf("达到最大重试次数 %d，章节 %s 放弃获取。\n", maxRetries, chapterID)
		}
	}

	return zero, fmt.Errorf("获取章节 %s 失败: %w", chapterID, err)
}

// EbookPages 使用默认大画布布局的 EbookPages
func (s *Service) EbookPages(chapterID, token string, index, count, offset int) (pages *EbookPage, err error) {
	return s.EbookPagesSized(chapterID, token, index, count, offset, EbookPageLayout{})
}

// EbookPagesSized 按指定布局获取页面（layout 零值回落默认大画布）；
// 限流、退避与默认路径完全一致
func (s *Service) EbookPagesSized(chapterID, token string, index, count, offset int, layout EbookPageLayout) (pages *EbookPage, err error) {
	operation := func() (*EbookPage, error) {
		// 在请求之前检查并等待合适的时间间隔
		// 使用全局令牌桶限流器来平衡并发请求速率
		waitForNextRequest()

		// 请求API获取数据
		body, err := s.reqEbookPagesSized(chapterID, token, index, count, offset, layout)
		if err != nil {
			// 记录请求失败
			recordRequestFailure(err)
			return nil, err
		}
		defer body.Close()

		var p *EbookPage
		if err = handleJSONParse(body, &p); err != nil {
			// 记录请求失败
			recordRequestFailure(err)
			return nil, err
		}

		// h.c=0 但 c 为 null 时解出 nil：正常空章节的 c 是空数组，
		// null 意味着响应异常（如被服务端拦截），按失败处理
		if p == nil {
			err := fmt.Errorf("章节 %s 返回的页面数据为空", chapterID)
			recordRequestFailure(err)
			return nil, err
		}

		// 请求成功，记录成功状态
		recordRequestSuccess()

		return p, nil
	}

	return withRetry(operation, chapterID)
}

// EbookDetail get ebook detail
func (s *Service) EbookDetail(enid string) (detail *EbookDetail, err error) {
	operation := func() (*EbookDetail, error) {
		body, err := s.reqEbookDetail(enid)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		var d *EbookDetail
		if err = handleJSONParse(body, &d); err != nil {
			return nil, err
		}
		return d, nil
	}
	return withRetry(operation, "book-detail")
}

// EbookReadToken get ebook read token
func (s *Service) EbookReadToken(enid string) (t *Token, err error) {
	operation := func() (*Token, error) {
		body, err := s.reqEbookReadToken(enid)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		var token *Token
		if err = handleJSONParse(body, &token); err != nil {
			return nil, err
		}
		return token, nil
	}
	return withRetry(operation, "read-token")
}

// EbookInfo get ebook info
// include book block, book TOC, epubPath etc
func (s *Service) EbookInfo(token string) (info *EbookInfo, err error) {
	operation := func() (*EbookInfo, error) {
		body, err := s.reqEbookInfo(token)
		if err != nil {
			return nil, err
		}
		defer body.Close()
		var i *EbookInfo
		if err = handleJSONParse(body, &i); err != nil {
			return nil, err
		}
		return i, nil
	}
	return withRetry(operation, "book-info")
}

// EbookVIPInfo get ebook vip info
func (s *Service) EbookVIPInfo() (info *EbookVIPInfo, err error) {
	operation := func() (*EbookVIPInfo, error) {
		body, err := s.reqEbookVIPInfo()
		if err != nil {
			return nil, err
		}
		defer body.Close()
		var i *EbookVIPInfo
		if err = handleJSONParse(body, &i); err != nil {
			return nil, err
		}
		return i, nil
	}
	return withRetry(operation, "vip-info")
}

// Catalog ebook catalog
type Catalog struct {
	Level     int    `json:"level"`
	Text      string `json:"text"`
	Href      string `json:"href"`
	PlayOrder int    `json:"playOrder"`
}

// Press ebook press info
type Press struct {
	Name  string `json:"name"`
	Brief string `json:"brief"`
}

// EbookDetail ebook detail
type EbookDetail struct {
	ID                  int           `json:"id"`
	Title               string        `json:"title"`
	Style               int           `json:"style"`
	Cover               string        `json:"cover"`
	Count               int           `json:"count"`
	Price               string        `json:"price"`
	Status              int           `json:"status"`
	OperatingTitle      string        `json:"operating_title"`
	OtherShareTitle     string        `json:"other_share_title"`
	OtherShareSummary   string        `json:"other_share_summary"`
	AuthorInfo          string        `json:"author_info"`
	BookAuthor          string        `json:"book_author"`
	PublishTime         string        `json:"publish_time"`
	CatalogList         []Catalog     `json:"catalog_list"`
	BookIntro           string        `json:"book_intro"`
	BSpecialPrice       string        `json:"b_special_price"`
	CurrentPrice        string        `json:"current_price"`
	IsBuy               bool          `json:"is_buy"`
	IsTrial             bool          `json:"is_trial"`
	IsTtsSwitch         bool          `json:"is_tts_switch"`
	LogID               string        `json:"log_id"`
	LogType             string        `json:"log_type"`
	OriginalPrice       string        `json:"original_price"`
	AuthorList          []string      `json:"author_list"`
	CanTrialRead        bool          `json:"can_trial_read"`
	TrialReadProportion string        `json:"trial_read_proportion"`
	WithVideo           bool          `json:"with_video"`
	Enid                string        `json:"enid"`
	BOverseasPurchase   int           `json:"b_overseas_purchase"`
	RankName            string        `json:"rank_name"`
	RankNum             int           `json:"rank_num"`
	IsVipBook           int           `json:"is_vip_book"`
	IsOnBookshelf       bool          `json:"is_on_bookshelf"`
	ProductScore        string        `json:"product_score"`
	ReadTime            int           `json:"read_time"`
	ReadNumber          []interface{} `json:"read_number"`
	Press               Press         `json:"press"`
	DoubanScore         string        `json:"douban_score"`
	ClassifyName        string        `json:"classify_name"`
	ClassifyID          int           `json:"classify_id"`
	AddStudylistDdURL   string        `json:"add_studylist_dd_url"`
}

// EbookBlock ebook block
type EbookBlock struct {
	ChapterID   string `json:"chapterId"`
	SectionID   string `json:"sectionID"`
	EndOffset   int    `json:"endOffset"`
	StartOffset int    `json:"startOffset"`
}

// EbookOrders ebook orders
type EbookOrders struct {
	ChapterID  string `json:"chapterId"`
	PathInEpub string `json:"pathInEpub"`
}

// EbookToc ebook toc
type EbookToc struct {
	Href      string `json:"href"`
	Level     int    `json:"level"`
	PlayOrder int    `json:"playOrder"`
	Offset    int    `json:"offset"`
	Text      string `json:"text"`
}

type EbookInfoPage struct {
	Cid         string `json:"cid"`
	EndOffset   int    `json:"end_offset"`
	PageNum     int    `json:"page_num"`
	StartOffset int    `json:"start_offset"`
}

type EbookPage struct {
	IsEnd bool `json:"is_end"`
	Pages []struct {
		BeginOffset           int64  `json:"begin_offset"`
		EndOffset             int64  `json:"end_offset"`
		IsFirst               bool   `json:"is_first"`
		IsLast                bool   `json:"is_last"`
		Svg                   string `json:"svg"`
		ViewHeighToChapterTop int64  `json:"view_heigh_to_chapter_top"`
	} `json:"pages"`
}

// EbookInfo ebook info
type EbookInfo struct {
	BookInfo struct {
		EbookBlock [][]EbookBlock   `json:"block"`
		Orders     []EbookOrders    `json:"orders"`
		Toc        []utils.EbookToc `json:"toc"`
		Pages      []EbookInfoPage  `json:"pages"`
	} `json:"bookInfo"`
}

// EbookVIPInfo ebook vip info
type EbookVIPInfo struct {
	UID                int           `json:"uid"`
	Nickname           string        `json:"nickname"`
	Slogan             string        `json:"slogan"`
	Avatar             string        `json:"avatar"`
	AvatarS            string        `json:"avatar_s"`
	MonthCount         int           `json:"month_count"`
	TotalCount         int           `json:"total_count"`
	WeekCount          int           `json:"week_count"`
	FinishedCount      int           `json:"finished_count"`
	SavePrice          string        `json:"save_price"`
	IsVip              bool          `json:"is_vip"`
	BeginTime          int           `json:"begin_time"`
	EndTime            int           `json:"end_time"`
	EnterpriseEndTime  int           `json:"enterprise_end_time"`
	ExpireTime         int           `json:"expire_time"`
	SurplusTime        int           `json:"surplus_time"`
	IsExpire           bool          `json:"is_expire"`
	CardID             int           `json:"card_id"`
	CardType           int           `json:"card_type"`
	PriceDesc          string        `json:"price_desc"`
	IsBuyMonthDiscount bool          `json:"is_buy_month_discount"`
	MonthDiscountPrice int           `json:"month_discount_price"`
	DdURL              string        `json:"dd_url"`
	ErrTips            string        `json:"err_tips"`
	VStateValue        int           `json:"v_state_value"`
	UpgradeTips        []interface{} `json:"upgrade_tips"`
}

type EbookCommentList struct {
	EbookScore EbookScore `json:"ebook_score"`
	SelfInfo   SelfInfo   `json:"self_info"`
	List       []Comment  `json:"list"`
	Total      int        `json:"total"`
	Book       Book       `json:"book"`
}

type SelfInfo struct {
	Score      int `json:"score"`
	AuditState int `json:"audit_state"`
}

type Book struct {
	BookType int `json:"book_type"`
}

type EbookScore struct {
	Id           int      `json:"id"`
	Pid          int      `json:"pid"`
	Ptype        int      `json:"ptype"`
	Isbn         string   `json:"isbn"`
	AverageScore string   `json:"average_score"`
	ScoreInfo    []string `json:"score_info"`
	CreateTime   string   `json:"create_time"`
	UpdateTime   string   `json:"update_time"`
	Total        string   `json:"total"`
	Status       int      `json:"status"`
	BookStatus   int      `json:"book_status"`
}

type EbookShelfAddResp struct {
	Data EbookShelfAddData `json:"data"`
}

type EbookShelfAddData struct {
	N     int `json:"n"`
	Count int `json:"count"`
}

// EbookCommentList get ebook comment list
// sort like_count
func (s *Service) EbookCommentList(id, sort string, page, limit int) (list *EbookCommentList, err error) {

	body, err := s.reqEbookCommentList(id, sort, page, limit)
	if err != nil {
		return
	}
	defer body.Close()
	if err = handleJSONParse(body, &list); err != nil {
		return
	}
	return
}

// EbookShelfAdd add ebook shelf
func (s *Service) EbookShelfAdd(ids []string) (resp *EbookShelfAddResp, err error) {

	body, err := s.reqEbookShelfAdd(ids)
	if err != nil {
		return
	}
	defer body.Close()
	if err = handleJSONParse(body, &resp); err != nil {
		return
	}
	return
}

// EbookShelfRemove remove from ebook shelf
func (s *Service) EbookShelfRemove(ids []string) (resp *EbookShelfAddResp, err error) {

	body, err := s.reqEbookShelfRemove(ids)
	if err != nil {
		return
	}
	defer body.Close()
	if err = handleJSONParse(body, &resp); err != nil {
		return
	}
	return
}
