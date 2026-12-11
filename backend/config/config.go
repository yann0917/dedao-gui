package config

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"

	jsoniter "github.com/json-iterator/go"
	"github.com/yann0917/dedao-gui/backend/services"
	"github.com/yann0917/dedao-gui/backend/utils"
)

const (
	// EnvConfigDir 配置路径环境变量
	EnvConfigDir = "DEDAO_GO_CONFIG_DIR"
	// Name 配置文件名
	Name = "config.json"
)

var (
	configFilePath = filepath.Join(GetConfigDir(), Name)

	// Instance 配置信息 全局调用
	Instance *ConfigsData
)

func init() {
	Instance = new(ConfigsData)
	Instance.configFilePath = configFilePath
	if err := Instance.init(); err != nil {
		log.Fatal(err)
	}
}

// DedaoUsers user
type DedaoUsers []*Dedao

// ConfigsData Configs data
type ConfigsData struct {
	AcitveUID string
	// ImaClientID ima 开放接口 Client ID（设置项，可为空）
	ImaClientID string
	// ImaAPIKey ima 开放接口 API Key（设置项，可为空）
	ImaAPIKey      string
	Users          DedaoUsers
	activeUser     *Dedao
	configFilePath string
	configFile     *os.File
	fileMu         sync.Mutex
	service        *services.Service
}

type configJSONExport struct {
	AcitveUID   string
	ImaClientID string
	ImaAPIKey   string
	Users       DedaoUsers
}

// Init 初始化配置
func (c *ConfigsData) init() error {
	if c.configFilePath == "" {
		return errors.New("配置文件未找到")
	}

	// 从配置文件中加载配置
	err := c.loadConfigFromFile()
	if err != nil {
		return err
	}

	// 初始化登陆用户信息
	err = c.initActiveUser()
	if err != nil {
		return nil
	}

	if c.activeUser != nil {
		c.service = c.activeUser.New()
	}

	return nil
}

func (c *ConfigsData) initActiveUser() error {
	// 如果已经初始化过，则跳过
	if c.AcitveUID != "" && c.activeUser != nil && c.activeUser.UIDHazy == c.AcitveUID {
		return nil
	}

	if c.AcitveUID == "" && c.activeUser != nil {
		c.AcitveUID = c.activeUser.UIDHazy
		return nil
	}

	if c.AcitveUID != "" {
		for _, user := range c.Users {
			if user.UIDHazy == c.AcitveUID {
				c.activeUser = user
				return nil
			}
		}
	}

	if c.AcitveUID == "" && len(c.Users) == 0 {
		c.activeUser = new(Dedao)
	}

	if len(c.Users) > 0 {
		return errors.New("存在登录的用户，可以进行切换登录用户")
	}

	return errors.New("未登陆")
}

// Save 保存配置
func (c *ConfigsData) Save() error {
	err := c.lazyOpenConfigFile()
	if err != nil {
		return err
	}

	c.fileMu.Lock()
	defer c.fileMu.Unlock()

	// 保存配置的数据
	conf := configJSONExport{
		AcitveUID:   c.AcitveUID,
		ImaClientID: c.ImaClientID,
		ImaAPIKey:   c.ImaAPIKey,
		Users:       c.Users,
	}

	data, err := jsoniter.MarshalIndent(conf, "", " ")

	if err != nil {
		return err
	}

	// 减掉多余的部分
	err = c.configFile.Truncate(int64(len(data)))
	if err != nil {
		// fmt.Println(err)
		return err
	}

	_, err = c.configFile.Seek(0, io.SeekStart)
	if err != nil {
		// fmt.Println(err)
		return err
	}

	_, err = c.configFile.Write(data)
	if err != nil {
		// fmt.Println(err)
		return err
	}

	return nil
}

func (c *ConfigsData) loadConfigFromFile() error {
	err := c.lazyOpenConfigFile()
	if err != nil {
		return err
	}

	info, err := c.configFile.Stat()
	if err != nil {
		return err
	}

	if info.Size() == 0 {
		return c.Save()
	}

	c.fileMu.Lock()
	defer c.fileMu.Unlock()

	_, err = c.configFile.Seek(0, io.SeekStart)
	if err != nil {
		return nil
	}

	// 从配置文件中加载配置
	decoder := jsoniter.NewDecoder(c.configFile)
	var conf configJSONExport
	decoder.Decode(&conf)

	c.AcitveUID = conf.AcitveUID
	c.ImaClientID = conf.ImaClientID
	c.ImaAPIKey = conf.ImaAPIKey
	c.Users = conf.Users
	return nil
}

func (c *ConfigsData) lazyOpenConfigFile() (err error) {
	if c.configFile != nil {
		return nil
	}
	c.fileMu.Lock()
	os.MkdirAll(filepath.Dir(c.configFilePath), 0700)
	c.configFile, err = os.OpenFile(c.configFilePath, os.O_CREATE|os.O_RDWR, 0600)
	c.fileMu.Unlock()

	if err != nil {
		if os.IsPermission(err) {
			return
		}
		if os.IsExist(err) {
			return
		}
		return
	}
	return
}

func (c *ConfigsData) DeleteConfigFile() (err error) {
	if c.configFilePath == "" {
		return nil
	}
	// 先关闭并重置句柄：句柄残留时同进程内后续 Save() 会经 lazyOpenConfigFile
	// 早退，把数据写进已删除文件的幽灵 inode，磁盘上不会重新出现
	c.fileMu.Lock()
	if c.configFile != nil {
		_ = c.configFile.Close()
		c.configFile = nil
	}
	c.fileMu.Unlock()

	err = os.Remove(c.configFilePath)
	if err != nil && os.IsNotExist(err) {
		err = nil
	}
	return
}

// New config
func New(configFilePath string) *ConfigsData {
	c := &ConfigsData{
		configFilePath: configFilePath,
	}

	return c
}

// GetConfigDir config file dir
func GetConfigDir() string {
	configDir, ok := os.LookupEnv(EnvConfigDir)
	if ok {
		if filepath.IsAbs(configDir) {
			return configDir
		}
	}
	home, ok := os.LookupEnv("HOME")
	if ok {
		return filepath.Join(home, ".config", "dedao")
	}

	return filepath.Join("/tmp", "dedao")
}

// ActiveUserService user
func (c *ConfigsData) ActiveUserService() *services.Service {
	if c.service == nil {
		c.service = c.activeUser.New()
	}
	return c.service
}

// SetUser set user
func (c *ConfigsData) SetUser(u *Dedao) (*Dedao, *services.User, error) {
	ser := services.NewService(&u.CookieOptions)
	user, err := ser.User()
	if err != nil {
		return nil, nil, err
	}

	c.DeleteUser(&User{UIDHazy: user.UIDHazy})

	dedao := &Dedao{
		User: User{
			UIDHazy: user.UIDHazy,
			Name:    user.Nickname,
			Avatar:  user.Avatar,
		},
		CookieOptions: u.CookieOptions,
	}
	c.Users = append(c.Users, dedao)
	c.setActiveUser(dedao)
	// service 在进程启动时构建并缓存了当时的 cookie，登录后必须重建才能带上新 cookie
	c.service = nil
	return dedao, user, nil
}

// DeleteUser delete
func (c *ConfigsData) DeleteUser(u *User) {
	for k, user := range c.Users {
		if user.UIDHazy == u.UIDHazy {
			c.Users = append(c.Users[:k], c.Users[k+1:]...)
			break
		}
	}
}

// ActiveUser active user
func (c *ConfigsData) ActiveUser() *Dedao {
	return c.activeUser
}

func (c *ConfigsData) setActiveUser(u *Dedao) {
	c.AcitveUID = u.UIDHazy
	c.activeUser = u
}

// LoginUserCount 登录用户数量
func (c *ConfigsData) LoginUserCount() int {
	return len(c.Users)
}

// SwitchUser switch user
func (c *ConfigsData) SwitchUser(u *User) error {
	for _, user := range c.Users {
		if user.UIDHazy == u.UIDHazy {
			c.setActiveUser(user)
			c.service = nil // 重建 service，让后续请求带上新用户的 cookie
			err := c.Save()
			return err
		}
	}
	return errors.New("用户不存在")
}

// ResetActiveUser 登出时清空内存中的账号与 service，避免后续请求仍携带旧 cookie
func (c *ConfigsData) ResetActiveUser() {
	c.AcitveUID = ""
	c.Users = nil
	c.activeUser = new(Dedao)
	c.service = nil
}

// SetImaCredentials 保存 ima 开放接口凭证（设置项，随 config.json 持久化）
func (c *ConfigsData) SetImaCredentials(clientID, apiKey string) error {
	c.ImaClientID = clientID
	c.ImaAPIKey = apiKey
	return c.Save()
}

// ImaCredentials 读取 ima 开放接口凭证
func (c *ConfigsData) ImaCredentials() (clientID, apiKey string) {
	return c.ImaClientID, c.ImaAPIKey
}

// ImaSendRecord ima 发送记录（防止重复同步到知识库/笔记）
type ImaSendRecord struct {
	Enid     string `json:"enid"`
	Title    string `json:"title"`
	Target   string `json:"target"`   // kb-知识库 / note-笔记
	DestID   string `json:"destId"`   // 知识库 ID；笔记为空
	DestName string `json:"destName"` // 知识库名称；笔记为「笔记」
	RefID    string `json:"refId"`    // 知识库 media_id / 笔记 note_id
	FileName string `json:"fileName"` // 入库文件名（仅 kb）
	SentAt   int64  `json:"sentAt"`
}

const imaSendRecordPrefix = "ima_sent"

func imaSendRecordKey(enid, target, destID string) string {
	return imaSendRecordPrefix + ":" + enid + "|" + target + "|" + destID
}

// SetImaSendRecord 写入发送成功记录
func (c *ConfigsData) SetImaSendRecord(record *ImaSendRecord) error {
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return err
	}
	return db.Set(imaSendRecordKey(recordKeyPart(record.Enid), record.Target, recordKeyPart(record.DestID)), record)
}

// GetImaSendRecord 查询发送记录，不存在返回 false
func (c *ConfigsData) GetImaSendRecord(enid, target, destID string) (*ImaSendRecord, bool) {
	db, err := utils.GetBadgerDB(utils.GetDefaultBadgerDBPath())
	if err != nil {
		return nil, false
	}
	var record ImaSendRecord
	if err := db.Get(imaSendRecordKey(recordKeyPart(enid), target, recordKeyPart(destID)), &record); err != nil {
		return nil, false
	}
	return &record, true
}

// recordKeyPart 记录键中禁用 "|" 分隔符，避免 enid/destID 注入破坏键结构
func recordKeyPart(part string) string {
	return strings.ReplaceAll(part, "|", "_")
}
