// Package fnos 实现飞牛 NAS Web 的 HTTP 登录客户端。
package fnos

import (
	"bytes"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"fnos-hdmi/internal/logger"
)

// 飞牛 Web 的登录与用户信息接口路径。
const (
	loginPath    = "/v/api/v1/login"
	userInfoPath = "/v/api/v1/user/info"
)

// tokenHeader 是飞牛 Web 传递登录令牌的请求头。
const tokenHeader = "Trim-MC-token"

// userAgent 为所有出站请求设置的统一标识。
const userAgent = "fnos-hdmi"

// log 是包级日志器，仅输出到 stderr。
var log = logger.New("", false)

// LoginResponse 是 /v/api/v1/login 的响应体。
type LoginResponse struct {
	Token   string `json:"token"`
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// Client 持有飞牛 Web 登录所需的基础地址、凭据与缓存的令牌。
type Client struct {
	baseURL  string
	username string
	password string
	token    string
	hc       *http.Client
}

// NewClient 创建登录客户端，baseURL 为飞牛 Web 的地址。
func NewClient(baseURL, username, password string) *Client {
	return &Client{
		baseURL:  strings.TrimRight(baseURL, "/"),
		username: username,
		password: password,
		hc:       &http.Client{Timeout: 10 * time.Second},
	}
}

// Login 使用 md5 密码、随机 nonce 与时间戳签名后提交登录，
// 成功时缓存令牌并返回。
func (c *Client) Login() (string, error) {
	nonce := randomNonce()
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	passMD5 := md5Hex(c.password)
	sign := SignAuthx(nonce, timestamp, passMD5)

	log.Debugf("登录用户: %s 密码: %s", c.username, truncate(c.password))

	body := struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}{Username: c.username, Password: passMD5}

	query := fmt.Sprintf("%s?nonce=%s&timestamp=%s&sign=%s", loginPath, nonce, timestamp, sign)
	var resp LoginResponse
	if err := c.post(query, body, &resp); err != nil {
		return "", fmt.Errorf("登录失败: %s", err)
	}
	if resp.Code != 0 {
		detail := resp.Message
		if detail == "" {
			detail = "业务码 " + strconv.Itoa(resp.Code)
		}
		return "", fmt.Errorf("登录失败: %s", detail)
	}
	if resp.Token == "" {
		if resp.Message != "" {
			return "", fmt.Errorf("登录失败: %s", resp.Message)
		}
		return "", errors.New("请检查账号密码是否正确")
	}

	c.token = resp.Token
	log.Infof("fnOS 登录成功")
	return resp.Token, nil
}

// VerifyToken 校验已有令牌是否仍然有效。
func (c *Client) VerifyToken(token string) error {
	nonce := randomNonce()
	timestamp := strconv.FormatInt(time.Now().Unix(), 10)
	sign := SignAuthx(nonce, timestamp, token)
	query := fmt.Sprintf("%s?nonce=%s&timestamp=%s&sign=%s", userInfoPath, nonce, timestamp, sign)

	req, err := http.NewRequest(http.MethodGet, c.baseURL+query, nil)
	if err != nil {
		return fmt.Errorf("校验令牌失败: %w", err)
	}
	req.Header.Set(tokenHeader, token)
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("校验令牌失败: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		log.Debugf("校验令牌状态码 %d", resp.StatusCode)
		return errors.New("已保存的令牌失效")
	}
	// 关键：飞牛的业务失败也可能返回 HTTP 200 + code!=0。
	// 旧逻辑只看状态码，会把失效令牌当成有效，自动登录因此「看起来没反应」。
	var info struct {
		Code    int             `json:"code"`
		Msg     string          `json:"msg"`
		Message string          `json:"message"`
		Data    json.RawMessage `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&info); err != nil {
		return fmt.Errorf("校验令牌失败: 解析响应失败: %w", err)
	}
	if info.Code != 0 {
		detail := info.Msg
		if detail == "" {
			detail = info.Message
		}
		if detail == "" {
			detail = "业务码 " + strconv.Itoa(info.Code)
		}
		log.Debugf("校验令牌业务失败 code=%d msg=%s", info.Code, detail)
		return errors.New("已保存的令牌失效: " + detail)
	}
	if len(info.Data) == 0 || string(info.Data) == "null" {
		return errors.New("已保存的令牌失效: 用户信息为空")
	}
	return nil
}

// post 向 path（可含查询串）发起 JSON POST 请求，带 JSON 公共请求头，
// 并把响应体解析到 out。
func (c *Client) post(path string, body, out any) error {
	data, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequest(http.MethodPost, c.baseURL+path, bytes.NewReader(data))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)

	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("请求失败: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("读取响应失败: %w", err)
	}
	trimmed := bytes.TrimSpace(raw)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s 返回 HTTP %d: %s", path, resp.StatusCode, truncate(string(trimmed)))
	}
	// 新版 fnOS 可能已经移除/改掉旧 Web 登录路径，网关会直接返回 SPA 的
	// index.html（HTTP 200 + '<!doctype html>'），JSON 解码就会报 invalid character '<'。
	if len(trimmed) > 0 && trimmed[0] == '<' {
		return fmt.Errorf("%s 返回 HTML（接口路径可能已变更或被网关拦截）: %s", path, truncate(string(trimmed)))
	}
	if err := json.Unmarshal(trimmed, out); err != nil {
		return fmt.Errorf("解析 %s 响应失败: %w; 响应开头: %s", path, err, truncate(string(trimmed)))
	}
	return nil
}

// SignAuthx 计算飞牛 authx 签名：nonce、时间戳与密码摘要的 md5 组合。
func SignAuthx(nonce, timestamp, password string) string {
	return md5Hex(nonce + timestamp + password)
}

// md5Hex 返回 s 的 md5 十六进制摘要。
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// randomNonce 生成 16 字节的随机十六进制 nonce。
func randomNonce() string {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return strconv.FormatInt(time.Now().UnixNano(), 16)
	}
	return hex.EncodeToString(buf)
}

// truncate 对过长的敏感串做日志脱敏截断。
func truncate(s string) string {
	if len(s) <= 16 {
		return s
	}
	return s[:6] + "***"
}
