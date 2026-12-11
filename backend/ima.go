package backend

import (
	"context"
	"fmt"
	"strings"
	"time"

	jsoniter "github.com/json-iterator/go"
	"github.com/wailsapp/wails/v3/pkg/application"

	"github.com/yann0917/dedao-gui/backend/app"
	"github.com/yann0917/dedao-gui/backend/config"
	"github.com/yann0917/dedao-gui/backend/services"
	"github.com/yann0917/dedao-gui/backend/utils"
	ima "github.com/yann0917/ima-go"
)

// imaArticleAppID 文稿详情接口固定 appID
const imaArticleAppID = "1632426125495894021"

// imaSendInterval 批量发送逐篇固定间隔（严格串行，无并发）
const imaSendInterval = time.Second

// imaSendEvent 批量发送进度事件（ima:send:update），CourseEnid 用于前端区分任务
type ImaSendEvent struct {
	CourseEnid  string `json:"courseEnid"`
	Type        string `json:"type"` // progress / log / done / error
	Level       string `json:"level"`
	Message     string `json:"message"`
	Current     int    `json:"current"`
	Total       int    `json:"total"`
	Progress    int    `json:"progress"`
	CurrentName string `json:"currentName"`
}

type ImaStatus struct {
	Configured bool   `json:"configured"`
	Source     string `json:"source"`
	ClientID   string `json:"clientId"`
}

type ImaSendRequest struct {
	Target            string `json:"target"` // kb-知识库 / note-笔记
	KnowledgeBaseID   string `json:"knowledgeBaseId"`
	KnowledgeBaseName string `json:"knowledgeBaseName"` // 仅用于展示发送记录
	AllowDuplicate    bool   `json:"allowDuplicate"`
	Resend            bool   `json:"resend"`       // 忽略同步记录重新发送
	NotebookName      string `json:"notebookName"` // 笔记目标：归档笔记本名称或 ID（不存在时自动创建）

	AType      int    `json:"aType"`      // 单篇发送：1-课程文稿 2-听书文稿
	EnID       string `json:"enid"`       // 单篇发送：文章 enid
	CourseEnID string `json:"courseEnid"` // 整课批量发送：课程 enid
	Title      string `json:"title"`
}

type ImaSendResponse struct {
	// 单篇发送结果
	Title    string `json:"title"`
	RefID    string `json:"refId"`    // 知识库 media_id / 笔记 note_id
	FileName string `json:"fileName"` // 入库文件名（仅知识库）

	// 整课批量：异步执行，进度通过 ima:send:update 事件推送
	Batch      bool   `json:"batch"`
	CourseEnid string `json:"courseEnid"`
	Total      int    `json:"total"`
}

// ImaStatus 查询 ima 凭证配置状态
func (a *App) ImaStatus() (*ImaStatus, error) {
	clientID, apiKey := config.Instance.ImaCredentials()
	source := ima.CredentialSource(clientID, apiKey)
	if source == "" {
		return &ImaStatus{Configured: false}, nil
	}
	return &ImaStatus{Configured: true, Source: source, ClientID: maskClientID(clientID)}, nil
}

// SaveImaSettings 保存 ima 凭证（两项一起填写或一起清空）
func (a *App) SaveImaSettings(clientID, apiKey string) (*ImaStatus, error) {
	clientID = strings.TrimSpace(clientID)
	apiKey = strings.TrimSpace(apiKey)
	if (clientID == "") != (apiKey == "") {
		return nil, fmt.Errorf("Client ID 和 API Key 需要一起填写或一起清空")
	}
	if clientID != "" && !ima.IsConfigured(clientID, apiKey) {
		return nil, fmt.Errorf("凭证格式无效")
	}

	if err := config.Instance.SetImaCredentials(clientID, apiKey); err != nil {
		return nil, fmt.Errorf("保存 ima 设置失败：%w", err)
	}
	source := ima.CredentialSource(clientID, apiKey)
	return &ImaStatus{
		Configured: source != "",
		Source:     source,
		ClientID:   maskClientID(clientID),
	}, nil
}

// ImaKnowledgeBases 列出有权添加内容的知识库
func (a *App) ImaKnowledgeBases() ([]ima.KnowledgeBase, error) {
	client, err := resolveImaClient()
	if err != nil {
		return nil, err
	}
	list, err := client.ListAddableKnowledgeBases(context.Background())
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []ima.KnowledgeBase{}
	}
	return list, nil
}

// ImaNotebooks 列出用户自建笔记本
func (a *App) ImaNotebooks() ([]ima.Notebook, error) {
	client, err := resolveImaClient()
	if err != nil {
		return nil, err
	}
	list, err := client.ListNotebooks(context.Background())
	if err != nil {
		return nil, err
	}
	if list == nil {
		list = []ima.Notebook{}
	}
	return list, nil
}

// SendToIma 发送文稿到 ima：单篇同步返回；整课批量后台执行并推送 ima:send:update 事件
func (a *App) SendToIma(req ImaSendRequest) (*ImaSendResponse, error) {
	req.Target = strings.TrimSpace(req.Target)
	if req.Target != "kb" && req.Target != "note" {
		return nil, fmt.Errorf("发送目标无效，仅支持 知识库(kb) 或 笔记(note)")
	}
	if req.Target == "kb" && strings.TrimSpace(req.KnowledgeBaseID) == "" {
		return nil, fmt.Errorf("请先选择要发送到的知识库（ima 暂不支持通过接口创建知识库，请先在 ima 客户端创建）")
	}

	client, err := resolveImaClient()
	if err != nil {
		return nil, err
	}

	// 解析发送目标（记录与展示统一使用）
	var destID, destName string
	if req.Target == "kb" {
		destID = strings.TrimSpace(req.KnowledgeBaseID)
		destName = strings.TrimSpace(req.KnowledgeBaseName)
		if destName == "" {
			destName = destID
		}
	} else {
		destName = "笔记"
		if notebookName := strings.TrimSpace(req.NotebookName); notebookName != "" {
			notebook, err := client.ResolveOrCreateNotebook(context.Background(), notebookName)
			if err != nil {
				return nil, fmt.Errorf("解析笔记本失败：%w", err)
			}
			destID, destName = notebook.ID, notebook.Name
		}
	}

	if strings.TrimSpace(req.CourseEnID) != "" {
		return a.sendImaCourse(client, &req, destID, destName)
	}
	return a.sendImaArticle(client, &req, destID, destName)
}

// sendImaArticle 单篇发送：抓文稿 → 写入 ima → 记录，同步返回结果
func (a *App) sendImaArticle(client *ima.Client, req *ImaSendRequest, destID, destName string) (*ImaSendResponse, error) {
	req.EnID = strings.TrimSpace(req.EnID)
	if req.EnID == "" {
		return nil, fmt.Errorf("缺少文稿 enid 或课程 enid")
	}
	if req.AType != 1 && req.AType != 2 {
		req.AType = 1
	}

	if !req.Resend {
		if record, exists := config.Instance.GetImaSendRecord(req.EnID, req.Target, destID); exists {
			return nil, fmt.Errorf("该文稿已于 %s 同步到「%s」，勾选「忽略同步记录」可重新发送",
				time.Unix(record.SentAt, 0).Format("2006-01-02 15:04"), record.DestName)
		}
	}

	title, markdown, err := fetchImaArticleMarkdown(req.EnID, req.AType)
	if err != nil {
		return nil, err
	}

	var refID, fileName string
	err = ima.RetryOnRateLimit(func() error {
		refID, fileName, err = sendMarkdownToIma(client, req, destID, title, markdown, 0, 1)
		return err
	}, nil)
	if err != nil {
		return nil, err
	}

	_ = config.Instance.SetImaSendRecord(&config.ImaSendRecord{
		Enid:     req.EnID,
		Title:    title,
		Target:   req.Target,
		DestID:   destID,
		DestName: destName,
		RefID:    refID,
		FileName: fileName,
		SentAt:   time.Now().Unix(),
	})

	return &ImaSendResponse{Title: title, RefID: refID, FileName: fileName}, nil
}

// sendImaCourse 整课批量发送：收集文稿、预检重名后交给后台 goroutine，进度走事件
func (a *App) sendImaCourse(client *ima.Client, req *ImaSendRequest, destID, destName string) (*ImaSendResponse, error) {
	courseEnID := strings.TrimSpace(req.CourseEnID)
	service := config.Instance.ActiveUserService()
	courseInfo, err := service.CourseInfo(courseEnID)
	if err != nil {
		return nil, err
	}
	courseName := courseInfo.ClassInfo.Name

	count := courseInfo.ClassInfo.CurrentArticleCount
	if count == 0 {
		count = courseInfo.ClassInfo.PhaseNum
	}
	list, err := app.ArticleListAllByInfo(courseEnID, count, "")
	if err != nil {
		return nil, err
	}
	if len(list.List) == 0 {
		return nil, fmt.Errorf("课程「%s」没有可发送的文稿", courseName)
	}

	// 未重发的条目先过滤同步记录，预检与发送只处理待发送部分
	pending := make([]imaCourseItem, 0, len(list.List))
	for _, article := range list.List {
		if !req.Resend {
			if _, exists := config.Instance.GetImaSendRecord(article.Enid, req.Target, destID); exists {
				continue
			}
		}
		pending = append(pending, imaCourseItem{enid: article.Enid, title: article.Title, orderNum: article.OrderNum})
	}
	if len(pending) == 0 {
		return nil, fmt.Errorf("课程「%s」的 %d 篇文稿都已同步过，勾选「忽略同步记录」可重新发送", courseName, len(list.List))
	}

	// 知识库批量发送前统一重名预检，失败快速终止
	if req.Target == "kb" {
		names := make([]string, 0, len(pending))
		for _, item := range pending {
			names = append(names, imaKBFileName(item.title, item.orderNum, len(list.List)))
		}
		if duplicated, err := client.CheckRepeatedNames(context.Background(), destID, names); err != nil {
			return nil, err
		} else if len(duplicated) > 0 && !req.AllowDuplicate {
			return nil, fmt.Errorf("知识库中已存在同名文件：%s。可勾选「同名时保留副本」后重试", strings.Join(duplicated, "、"))
		}
	}

	go runImaCourseSend(courseEnID, client, req, destID, destName, pending, len(list.List))
	return &ImaSendResponse{Batch: true, CourseEnid: courseEnID, Total: len(pending)}, nil
}

// imaCourseItem 整课批量发送的待发送条目
type imaCourseItem struct {
	enid, title string
	orderNum    int
}

// runImaCourseSend 逐篇抓取文稿并写入 ima，进度通过 ima:send:update 事件推送；
// 已同步过的文稿默认跳过（resend=true 时强制重发），失败的篇目下次运行会重试
func runImaCourseSend(courseEnID string, client *ima.Client, req *ImaSendRequest, destID, destName string, pending []imaCourseItem, totalCount int) {
	emit := func(event ImaSendEvent) {
		event.CourseEnid = courseEnID
		application.Get().Event.Emit("ima:send:update", event)
	}

	total := len(pending)
	completed, failed := 0, 0
	var firstErr error
	failedTitles := make([]string, 0)

	emit(ImaSendEvent{Type: "progress", Total: total})

	for i, item := range pending {
		current := i + 1
		emit(ImaSendEvent{Type: "log", Level: "info", Message: fmt.Sprintf("正在发送（%d/%d）：%s", current, total, item.title), Current: current, Total: total, CurrentName: item.title})

		title, markdown, err := fetchImaArticleMarkdown(item.enid, 1)
		if err != nil {
			failed++
			failedTitles = append(failedTitles, item.title)
			if firstErr == nil {
				firstErr = err
			}
			emit(ImaSendEvent{Type: "log", Level: "error", Message: fmt.Sprintf("获取文稿失败（%d/%d）：%s，%v", current, total, item.title, err)})
			continue
		}

		var refID, fileName string
		err = ima.RetryOnRateLimit(func() error {
			refID, fileName, err = sendMarkdownToIma(client, req, destID, title, markdown, item.orderNum, totalCount)
			return err
		}, func(wait time.Duration, attempt, maxAttempts int) {
			emit(ImaSendEvent{Type: "log", Level: "warning", Message: fmt.Sprintf("触发 ima 频控，等待 %s 后自动重试（%d/%d）：%s", wait, attempt, maxAttempts, item.title)})
		})
		if err != nil {
			failed++
			failedTitles = append(failedTitles, item.title)
			if firstErr == nil {
				firstErr = err
			}
			emit(ImaSendEvent{Type: "log", Level: "error", Message: fmt.Sprintf("发送失败（%d/%d）：%s，%v", current, total, item.title, err)})
			continue
		}

		_ = config.Instance.SetImaSendRecord(&config.ImaSendRecord{
			Enid:     item.enid,
			Title:    title,
			Target:   req.Target,
			DestID:   destID,
			DestName: destName,
			RefID:    refID,
			FileName: fileName,
			SentAt:   time.Now().Unix(),
		})

		completed++
		emit(ImaSendEvent{Type: "progress", Progress: completed * 100 / total, Current: current, Total: total, CurrentName: item.title})

		// 严格串行 + 每篇固定间隔，避免触发 ima 频控（110021）与得到侧风控
		if current < total {
			time.Sleep(imaSendInterval)
		}
	}

	summary := fmt.Sprintf("发送完成：成功 %d 篇", completed)
	if failed > 0 {
		summary += fmt.Sprintf("，失败 %d 篇（%s）", failed, strings.Join(failedTitles, "、"))
	}
	if req.Target == "kb" {
		summary += fmt.Sprintf("，知识库「%s」", destName)
	} else if destID != "" {
		summary += fmt.Sprintf("，笔记本「%s」", destName)
	} else {
		summary += "，已保存为 ima 笔记"
	}

	if completed == 0 && failed > 0 && firstErr != nil {
		emit(ImaSendEvent{Type: "error", Level: "error", Message: firstErr.Error()})
		return
	}
	emit(ImaSendEvent{Type: "done", Level: "info", Message: summary, Progress: 100, Current: total, Total: total, CurrentName: summary})
}

// resolveImaClient 按 config → env → 配置文件 顺序解析凭证并构造客户端
func resolveImaClient() (*ima.Client, error) {
	clientID, apiKey := config.Instance.ImaCredentials()
	cred, err := ima.ResolveCredentials(clientID, apiKey)
	if err != nil {
		return nil, err
	}
	return ima.NewClient(cred), nil
}

func maskClientID(clientID string) string {
	if clientID == "" {
		return ""
	}
	if len(clientID) > 8 {
		return clientID[:4] + "****" + clientID[len(clientID)-4:]
	}
	return "****"
}

// fetchImaArticleMarkdown 抓取单篇文稿并转为 Markdown，优先请求指定类型，失败回退另一种
func fetchImaArticleMarkdown(enid string, aType int) (title, markdown string, err error) {
	service := config.Instance.ActiveUserService()

	primary, secondary := aType, 3-aType
	info, infoErr := service.ArticleInfo(enid, primary)
	if infoErr != nil {
		info, err = service.ArticleInfo(enid, secondary)
		if err != nil {
			return "", "", infoErr
		}
	}

	title = info.ArticleInfo.Title
	if title == "" {
		title = "文稿"
	}

	detail, err := service.ArticleDetail(info.DdArticleToken, enid, imaArticleAppID)
	if err != nil {
		return "", "", err
	}
	var contents []services.Content
	if err := jsoniter.UnmarshalFromString(detail.Content, &contents); err != nil {
		return "", "", err
	}
	return title, app.ContentsToMarkdown(contents), nil
}

// sendMarkdownToIma 按目标类型写入 ima，返回引用 ID（media_id/note_id）与最终文件名
func sendMarkdownToIma(client *ima.Client, req *ImaSendRequest, destID, title, markdown string, orderNum, totalCount int) (string, string, error) {
	if req.Target == "note" {
		// ima 笔记标题取自正文首个一级标题，标题不在首行时补写
		content := markdown
		if !strings.HasPrefix(strings.TrimSpace(content), "# ") {
			content = fmt.Sprintf("# %s\n\n%s", title, content)
		}
		noteID, err := client.ImportDoc(context.Background(), content, destID)
		return noteID, "", err
	}
	fileName := imaKBFileName(title, orderNum, totalCount)
	finalName, mediaID, err := client.UploadMarkdown(context.Background(), destID, fileName, markdown, req.AllowDuplicate)
	return mediaID, finalName, err
}

// imaKBFileName 知识库文件名：批量发送时加序号前缀保持课程顺序
func imaKBFileName(title string, orderNum, totalCount int) string {
	name := utils.FileName(title, "md")
	if orderNum > 0 && totalCount > 1 {
		name = fmt.Sprintf("%03d.%s", orderNum, name)
	}
	return name
}
