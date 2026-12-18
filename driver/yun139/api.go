package yun139

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk/logx"
	"github.com/robfig/cron/v3"
)

// Yun139Driver 移动云盘驱动（新版个人云 personal_new）
type Yun139Driver struct {
	Config *Config
	// providerID 宿主下发的 provider 主键，仅用于把刷新后的 Authorization 回写配置
	providerID uint32

	ProviderConfig  types.ProviderConfig
	configPersister types.ProviderConfigPersister

	// refresher Authorization 的解析/刷新/持久化
	refresher *tokenRefresher

	// cloudHost 个人云 API 主机
	cloudHost string

	// pendingPersist 构造期刷新时 configPersister 还没注入，标记待补写
	pendingPersist atomic.Bool

	// cron 定时刷新 Authorization（12 小时），Close 时停止
	cron *cron.Cron

	// uploadThread 并发上传分片数
	uploadThread int
	// customPartSize 自定义分片大小（字节），0=自动
	customPartSize int64

	client *http.Client
}

// GetType 获取存储驱动类型
func (d *Yun139Driver) GetType() string {
	return DriverID
}

// GetName 获取驱动名称
func (d *Yun139Driver) GetName() string {
	return DriverID
}

// GetConfig 获取驱动配置
func (d *Yun139Driver) GetConfig() any {
	return d.Config
}

// GetProviderConfig 获取存储提供者的类型化配置视图
func (d *Yun139Driver) GetProviderConfig() *types.ProviderConfig {
	return &d.ProviderConfig
}

// SetConfigPersister 注入配置持久化器（Authorization 刷新后持久化）
func (d *Yun139Driver) SetConfigPersister(p types.ProviderConfigPersister) {
	d.configPersister = p
}

// newHTTPClient 创建移动云 API 专用客户端
//
// 不设 http.Client.Timeout：分片直传与大文件下载途中会被强断，
// 只用 ResponseHeaderTimeout 约束响应头等待（与其它云盘驱动一致）。
func newHTTPClient() *http.Client {
	return &http.Client{
		Transport: &http.Transport{
			MaxIdleConns:          32,
			MaxIdleConnsPerHost:   16,
			MaxConnsPerHost:       32,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			DisableKeepAlives:     false,
		},
	}
}

// personalCloudHost 个人云 API 主机。
//
// 注意：这是一个「路由策略」接口返回的动态地址，不能硬编码——直接内置会在 DNS
// 层解析失败（实测 hierarchy.yun.139.com 在公共 DNS 上返回 NXDOMAIN）。
// 构造时由 d.resolveCloudHost 调用 routePolicyHost 查询后写入。
var personalCloudHost = ""

// routePolicyURL 路由策略查询接口。
//
// 该域名稳定可解析；个人云 API 主机需由它返回（见 personalCloudHost 注释）。
// 声明为 var 以便测试替换。
var routePolicyURL = "https://user-njs.yun.139.com/user/route/qryRoutePolicy"

// routePolicyResp 路由策略查询响应
type routePolicyResp struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Message string `json:"message"`
	Data    struct {
		RoutePolicyList []routePolicyItem `json:"routePolicyList"`
	} `json:"data"`
}

// routePolicyItem 单条路由策略
type routePolicyItem struct {
	ModName     string `json:"modName"`
	HttpsURL    string `json:"httpsUrl"`
	ModAddrType int    `json:"modAddrType"`
}

// queryRoutePolicy 查询各模块（personal/group/family）的 API 主机地址。
//
// 移动云的 API 主机不是固定域名，必须走 qryRoutePolicy 动态获取；硬编码会在 DNS
// 层解析失败（实测 hierarchy.yun.139.com 在公共 DNS 上 NXDOMAIN）。
func (d *Yun139Driver) queryRoutePolicy(ctx context.Context) (*routePolicyResp, error) {
	reqBody := map[string]any{
		"userInfo": map[string]any{
			"userType":    1,
			"accountType": 1,
			"accountName": d.account(),
		},
		"modAddrType": 1,
	}
	raw, err := marshalJSON(reqBody)
	if err != nil {
		return nil, err
	}

	// 该接口用同一个签名方案，但 host 是路由域名本身
	body, _, err := d.sendTo(ctx, routePolicyURL, http.MethodPost, raw)
	if err != nil {
		return nil, err
	}

	var resp routePolicyResp
	if err := json.Unmarshal(body, &resp); err != nil {
		return nil, fmt.Errorf("parse route policy response failed: %w", err)
	}
	if !resp.Success {
		return nil, fmt.Errorf("query route policy failed: code=%s, %s", resp.Code, resp.Message)
	}
	return &resp, nil
}

// resolveCloudHost 解析并缓存个人云 API 主机
func (d *Yun139Driver) resolveCloudHost(ctx context.Context) error {
	resp, err := d.queryRoutePolicy(ctx)
	if err != nil {
		return fmt.Errorf("resolve personal cloud host failed: %w", err)
	}
	for _, item := range resp.Data.RoutePolicyList {
		if item.ModName == "personal" {
			if item.HttpsURL == "" {
				return fmt.Errorf("route policy returned empty personal httpsUrl")
			}
			d.cloudHost = strings.TrimSuffix(item.HttpsURL, "/")
			return nil
		}
	}
	return fmt.Errorf("route policy has no personal entry")
}

// post 向个人云 API 发送带签名请求
func (d *Yun139Driver) post(ctx context.Context, endpoint string, body any, out any) error {
	raw, err := marshalJSON(body)
	if err != nil {
		return err
	}
	respBody, err := d.doRequest(ctx, http.MethodPost, endpoint, raw)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(respBody, out); err != nil {
		return fmt.Errorf("parse yun139 response failed: %w", err)
	}
	return nil
}

// sendTo 向指定完整 URL 发送带签名请求（用于路由查询等非个人云 host 的接口）
func (d *Yun139Driver) sendTo(ctx context.Context, fullURL, method string, raw []byte) ([]byte, bool, error) {
	authorization, err := d.currentAuthorization()
	if err != nil {
		return nil, false, err
	}
	body := bodyForSign(raw)
	randStr := randomString(16)
	ts := time.Now().Format("2006-01-02 15:04:05")
	sign := calSign(body, ts, randStr)

	var reader io.Reader
	if len(raw) > 0 {
		reader = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, fullURL, reader)
	if err != nil {
		return nil, false, err
	}
	setPersonalHeaders(req, authorization, ts, randStr, sign)
	req.Header.Set("Content-Type", "application/json")

	return d.execute(req)
}

// execute 发送请求并按统一规则解析响应
func (d *Yun139Driver) execute(req *http.Request) ([]byte, bool, error) {
	resp, err := d.client.Do(req)
	if err != nil {
		return nil, false, fmt.Errorf("yun139 request %s failed: %w", req.URL.Path, err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, false, fmt.Errorf("read yun139 response failed: %w", err)
	}

	var base BaseResp
	if err := json.Unmarshal(respBody, &base); err != nil {
		return nil, false, fmt.Errorf("parse yun139 response failed: %w, body=%s",
			err, truncateBody(string(respBody), 256))
	}
	if !base.Success {
		if isAuthError(respBody) {
			return respBody, true, nil
		}
		if resp.StatusCode != http.StatusOK {
			return respBody, false, fmt.Errorf("yun139 api error on %s (http %d): code=%s, %s",
				req.URL.Path, resp.StatusCode, base.Code, base.errMessage())
		}
		return respBody, false, fmt.Errorf("yun139 api error on %s: code=%s, %s",
			req.URL.Path, base.Code, base.errMessage())
	}
	return respBody, false, nil
}

// doRequest 组装签名请求头并发送，失败时按需重试
func (d *Yun139Driver) doRequest(ctx context.Context, method, endpoint string, raw []byte) ([]byte, error) {
	// 每次请求前确保 Authorization 有效（必要时自动续期）
	if err := d.ensureAuthorization(ctx); err != nil {
		return nil, err
	}

	respBody, authFailed, err := d.sendOnce(ctx, method, endpoint, raw)
	if err != nil {
		return nil, err
	}

	// 鉴权类失败：强制刷新 Authorization 后重试一次
	if authFailed {
		logx.C(ctx).Warnf("yun139 auth rejected on %s, forcing authorization refresh", endpoint)
		if err := d.forceRefresh(ctx); err != nil {
			return nil, err
		}
		respBody, _, err = d.sendOnce(ctx, method, endpoint, raw)
		if err != nil {
			return nil, err
		}
	}
	return respBody, nil
}

// sendOnce 发送一次带签名的请求（个人云 host + 端点）。
//
// 返回 authFailed=true 表示服务端判定为鉴权失败（响应体已带回，供上层决定是否
// 刷新重试）；此时 error 为 nil，避免把"可恢复的鉴权失败"当成传输错误抛出。
func (d *Yun139Driver) sendOnce(ctx context.Context, method, endpoint string,
	raw []byte) ([]byte, bool, error) {

	if d.host() == "" {
		return nil, false, fmt.Errorf(
			"yun139 personal cloud host is not resolved: call resolveCloudHost first")
	}
	return d.sendTo(ctx, d.host()+endpoint, method, raw)
}

// setPersonalHeaders 设置移动云个人云所需的固定请求头与签名头
func setPersonalHeaders(req *http.Request, authorization, ts, randStr, sign string) {
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Authorization", "Basic "+authorization)
	req.Header.Set("Caller", "web")
	req.Header.Set("Cms-Device", "default")
	req.Header.Set("Mcloud-Channel", "1000101")
	req.Header.Set("Mcloud-Client", "10701")
	req.Header.Set("Mcloud-Route", "001")
	req.Header.Set("Mcloud-Sign", ts+","+randStr+","+sign)
	req.Header.Set("Mcloud-Version", "7.14.0")
	req.Header.Set("x-DeviceInfo", "||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||")
	req.Header.Set("x-huawei-channelSrc", "10000034")
	req.Header.Set("x-inner-ntwk", "2")
	req.Header.Set("x-m4c-caller", "PC")
	req.Header.Set("x-m4c-src", "10002")
	req.Header.Set("x-SvcType", "1")
	req.Header.Set("X-Yun-Api-Version", "v1")
	req.Header.Set("X-Yun-App-Channel", "10000034")
	req.Header.Set("X-Yun-Channel-Source", "10000034")
	req.Header.Set("X-Yun-Client-Info",
		"||9|7.14.0|chrome|120.0.0.0|||windows 10||zh-CN|||dW5kZWZpbmVk||")
	req.Header.Set("X-Yun-Module-Type", "100")
	req.Header.Set("X-Yun-Svc-Type", "1")
}

// isAuthError 判断响应是否为鉴权失败
func isAuthError(respBody []byte) bool {
	var base BaseResp
	if err := json.Unmarshal(respBody, &base); err != nil {
		return false
	}
	if base.Success {
		return false
	}
	code := strings.ToUpper(base.Code)
	return strings.Contains(code, "AUTH") ||
		strings.Contains(code, "TOKEN") ||
		strings.Contains(code, "UNAUTHORIZED") ||
		strings.Contains(code, "FORBIDDEN") ||
		strings.Contains(code, "EXPIRE")
}

// host 返回个人云 API 主机（由 resolveCloudHost 解析后写入）
func (d *Yun139Driver) host() string {
	return d.cloudHost
}

// currentAuthorization 返回当前 Authorization
func (d *Yun139Driver) currentAuthorization() (string, error) {
	d.refresher.mu.Lock()
	defer d.refresher.mu.Unlock()
	if d.refresher.authorization == "" {
		return "", errMissingAuthorization
	}
	return d.refresher.authorization, nil
}

// ensureAuthorization 确保 Authorization 有效（按需刷新）
func (d *Yun139Driver) ensureAuthorization(ctx context.Context) error {
	// 构造期刷新拿到的 Authorization 这时 persister 才注入好，补写一次
	if d.pendingPersist.Load() {
		d.persistAuthorizationIfPossible()
	}
	return d.refresher.refresh(ctx, d.persistAuthorization)
}

// forceRefresh 强制刷新（忽略剩余有效期判断）
func (d *Yun139Driver) forceRefresh(ctx context.Context) error {
	d.refresher.mu.Lock()
	d.refresher.blockRefresh = false
	info, err := parseAuthorization(d.refresher.authorization)
	d.refresher.mu.Unlock()
	if err != nil {
		return fmt.Errorf("%w: %v", errAuthInvalid, err)
	}

	newToken, expireMillis, err := requestTokenRefresh(ctx, info.token, info.account)
	if err != nil {
		d.refresher.mu.Lock()
		d.refresher.blockRefresh = true
		d.refresher.mu.Unlock()
		return fmt.Errorf("%w: %v", errAuthInvalid, err)
	}

	newAuthorization := buildAuthorization(info,
		renewedTokenSegment(info.token, newToken, expireMillis, time.Now()))
	d.refresher.mu.Lock()
	d.refresher.authorization = newAuthorization
	d.refresher.account = info.account
	d.refresher.blockRefresh = false
	d.refresher.mu.Unlock()

	d.persistAuthorization(newAuthorization)
	return nil
}

// listFiles 列目录（游标分页）
func (d *Yun139Driver) listFiles(ctx context.Context, parentFileID string) ([]PersonalFileItem, error) {
	const pageSize = 100
	items := make([]PersonalFileItem, 0)
	cursor := ""

	for {
		var resp PersonalListResp
		err := d.post(ctx, endpointList, map[string]any{
			"parentFileId":   parentFileID,
			"orderBy":        "updated_at",
			"orderDirection": "DESC",
			"pageInfo": map[string]any{
				"pageCursor": cursor,
				"pageSize":   pageSize,
			},
		}, &resp)
		if err != nil {
			return nil, err
		}
		items = append(items, resp.Data.Items...)
		cursor = resp.Data.NextPageCursor
		if cursor == "" {
			break
		}
	}
	return items, nil
}

// getDownloadURL 取下载直链
func (d *Yun139Driver) getDownloadURL(ctx context.Context, fileID string) (string, error) {
	var resp DownloadURLResp
	if err := d.post(ctx, endpointGetDownloadUrl, map[string]any{"fileId": fileID}, &resp); err != nil {
		return "", err
	}
	if resp.Data.URL != "" {
		return resp.Data.URL, nil
	}
	if resp.URL != "" {
		return resp.URL, nil
	}
	return "", fmt.Errorf("empty download url for file %s", fileID)
}

// truncateBody 截断响应体用于错误信息
func truncateBody(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
