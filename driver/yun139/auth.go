package yun139

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"jenken827.com/jenken827/pfm/pkg/llog"
	"jenken827.com/jenken827/pfm/utils"
)

// errAuthInvalid Authorization 已失效且无法自动续期，需要用户重新复制
var errAuthInvalid = errors.New("139yun authorization has expired or is invalid: " +
	"please re-copy the Authorization header from yun.139.com and update the provider config")

// errMissingAuthorization 未配置 Authorization
var errMissingAuthorization = errors.New("139yun authorization is empty: " +
	"copy the Authorization header from yun.139.com (without the 'Basic ' prefix)")

// refreshThreshold 剩余有效期小于该值时主动刷新（15 天，同 OpenList）
const refreshThreshold = 15 * 24 * time.Hour

// tokenRefreshURL 移动云官方 token 刷新接口（XML 协议，无需账号密码）
var tokenRefreshURL = "https://aas.caiyun.feixin.10086.cn:443/tellin/authTokenRefresh.do"

// authInfo 从 Authorization 中解析出的信息
type authInfo struct {
	encryptKey string // 第 1 段
	account    string // 第 2 段（账号）
	token      string // 第 3 段中的 token 部分
	expiration int64  // 毫秒时间戳
}

// parseAuthorization 解析 base64 编码的 Authorization
//
// 格式：base64("encryptKey:account:token|xxx|xxx|expirationMillis")
func parseAuthorization(authorization string) (*authInfo, error) {
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(authorization))
	if err != nil {
		return nil, fmt.Errorf("authorization decode failed: %w", err)
	}
	parts := strings.Split(string(raw), ":")
	if len(parts) < 3 {
		return nil, errors.New("authorization is invalid: expected at least 3 colon-separated segments")
	}

	tokenParts := strings.Split(parts[2], "|")
	if len(tokenParts) < 4 {
		return nil, errors.New("authorization is invalid: token segment has fewer than 4 pipe-separated fields")
	}
	expiration, err := strconv.ParseInt(tokenParts[3], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("authorization expiration is invalid: %w", err)
	}

	return &authInfo{
		encryptKey: parts[0],
		account:    parts[1],
		token:      parts[2],
		expiration: expiration,
	}, nil
}

// buildAuthorization 用新 token 重新拼装 Authorization
func buildAuthorization(info *authInfo, newToken string) string {
	return base64.StdEncoding.EncodeToString(
		[]byte(info.encryptKey + ":" + info.account + ":" + newToken))
}

// needsRefresh 判断是否需要刷新：
//   - 已过期（expiration 为毫秒时间戳）→ 需要
//   - 剩余 ≤ 15 天 → 需要
func needsRefresh(info *authInfo, now time.Time) bool {
	remaining := time.Until(time.UnixMilli(info.expiration))
	return remaining <= refreshThreshold
}

// tokenRefresher 管理 Authorization 的解析、刷新与持久化
type tokenRefresher struct {
	mu sync.Mutex

	authorization string
	account       string

	// blockRefresh 刷新连续失败后置位，避免每次请求都打刷新接口
	blockRefresh bool
}

// refresh 按需刷新 Authorization：
//
//	剩余 > 15 天 → 直接返回
//	剩余 ≤ 15 天 → 调 authTokenRefresh 换新 token 并回写
//	已过期/解析失败/刷新失败 → 返回错误（blockRefresh 置位）
func (t *tokenRefresher) refresh(ctx context.Context, onRenewed func(string)) error {
	_, err := t.refreshWith(ctx, onRenewed, false)
	return err
}

// refreshPeriodically 定时巡检用：允许在被上次失败刹住后重试，
// 但**仍然只在剩余有效期 ≤ refreshThreshold 时真正刷新**。
//
// 定时任务不要无条件刷新：那会把仍然有效的 token 每 12 小时轮换一次，
// 服务端与命令行工具并行时还会互相覆盖 provider 配置。
// 返回 renewed 表示本次是否真的换了新 token。
func (t *tokenRefresher) refreshPeriodically(ctx context.Context,
	onRenewed func(string)) (bool, error) {
	return t.refreshWith(ctx, onRenewed, true)
}

// refreshWith 条件刷新实现；allowRetry 为 true 时忽略 blockRefresh（定时巡检）。
func (t *tokenRefresher) refreshWith(ctx context.Context, onRenewed func(string),
	allowRetry bool) (bool, error) {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.blockRefresh {
		if !allowRetry {
			// 带上触发原因：裸错误会让"授权失效"类事故只能靠翻日志时间线定位
			return false, fmt.Errorf("%w (refresh already blocked by a previous failure)", errAuthInvalid)
		}
		// 定时巡检负责重试：清掉刹车，继续按剩余有效期判断
		t.blockRefresh = false
	}

	info, err := parseAuthorization(t.authorization)
	if err != nil {
		t.blockRefresh = true
		return false, fmt.Errorf("%w: %v", errAuthInvalid, err)
	}

	// 剩余有效期充足，无需打扰服务端
	if !needsRefresh(info, time.Now()) {
		t.account = info.account
		return false, nil
	}

	if time.UnixMilli(info.expiration).Before(time.Now()) {
		t.blockRefresh = true
		// 带上第 4 字段的实际值：该字段是毫秒时间戳，一旦被写坏（见
		// renewedTokenSegment 注释）就会走到这里，打印出来可一眼定位。
		return false, fmt.Errorf("%w (expiration field = %s)",
			errAuthInvalid, time.UnixMilli(info.expiration).Format(time.RFC3339))
	}

	newToken, expireMillis, err := requestTokenRefresh(ctx, info.token, info.account)
	if err != nil {
		t.blockRefresh = true
		return false, fmt.Errorf("%w: %v", errAuthInvalid, err)
	}

	// 重建第三段：响应 token 视为**完整第三段**（与 OpenList util.go 的
	// base64(encryptKey:account:resp.Token) 一致），仅当它不是完整段时才回退为
	// "替换旧段首字段、保留其余后缀"。expiretime 只作兜底且按单位归一化。
	// 详见 renewedTokenSegment 注释（历史实现无条件用 expiretime 覆盖毫秒字段，
	// 一次"成功"的续期就把过期时间写成 1970 年）。
	newAuthorization := buildAuthorization(info,
		renewedTokenSegment(info.token, newToken, expireMillis, time.Now()))
	t.authorization = newAuthorization
	t.account = info.account
	t.blockRefresh = false

	if onRenewed != nil {
		onRenewed(t.authorization)
	}
	return true, nil
}

// renewedTokenSegment 用刷新接口的结果构造新的第三段。
//
// 第三段格式：<token>|<f1>|<f2>|<过期时间(毫秒)>|<签名>
//
// 权威来源是响应里的 token：参考实现 OpenList（drivers/139/util.go refreshToken）
// 直接把它当作完整第三段使用——`base64(splits[0] + ":" + splits[1] + ":" + resp.Token)`，
// 且**完全忽略** expiretime（其 types.go 里该字段声明为 int32，装不下毫秒时间戳）。
// 服务端返回的第三段自带正确的过期时间，因此这里不再覆盖它。
//
// 只有当响应 token 不是完整段（不含 "|"）时，才退化为"替换旧段首字段、保留其余后缀"，
// 此时再用 expiretime 兜底补第 4 字段。
//
// expiretime 只作兜底：响应不是完整段时用它补第 4 字段。该字段**按秒**换算成毫秒
// （`expiretimeUnit`），且换算结果必须合理。关键不变式：**绝不把过期时间改早**——
// 历史实现无条件 `parts[3] = expiretime`，而该字段语义是毫秒、接口返回的 expiretime
// 是秒，于是续期后第 4 字段变成 1970 年，此后所有请求都被判"授权已过期"，
// 驱动永久无法自愈（2026-10-02 事故：cron 00:00 续期"成功"，09:20 起 139 上传全挂）。
func renewedTokenSegment(oldSegment, newToken string, expireMillis int64, now time.Time) string {
	segment := newToken
	if !strings.Contains(newToken, "|") {
		// 响应不是完整段：替换旧段首字段，保留其余后缀
		parts := strings.Split(oldSegment, "|")
		if len(parts) == 0 {
			return newToken
		}
		parts[0] = newToken
		segment = strings.Join(parts, "|")
	}
	return applyExpireMillis(segment, expireMillis, now)
}

// expiretimeUnit 139 刷新接口 expiretime 的单位换算系数。
//
// 该字段单位没有官方约定（OpenList 的 types.go 声明为 int32 且 util.go 完全不使用）。
// 这里**按秒处理**（`expiretime * 1000` → 毫秒）。若日后实测单位有变，只改这一个常量。
const expiretimeUnit = 1000

// applyExpireMillis 仅在换算结果可信、且不早于现有值时，才更新第 4 字段（毫秒）。
func applyExpireMillis(segment string, expiretime int64, now time.Time) string {
	parts := strings.Split(segment, "|")
	if len(parts) < 4 {
		// 段内没有过期时间字段，无法补：保持原样，交给上层按解析失败处理
		return segment
	}
	expireMillis, ok := expiretimeToMillis(expiretime, now)
	if !ok {
		return segment
	}
	if current, err := strconv.ParseInt(parts[3], 10, 64); err == nil && current >= expireMillis {
		// 已有不早于新值的过期时间，保持不动（永不改早）
		return segment
	}
	parts[3] = strconv.FormatInt(expireMillis, 10)
	return strings.Join(parts, "|")
}

// expiretimeToMillis 把接口返回的 expiretime（按秒）换算为毫秒时间戳。
//
// 只做单位换算，不做单位猜测。另保留一道**合理性兜底**：换算结果必须落在
// (now, now+10 年) 内，否则视为服务端未给有效值而放弃更新——宁可少更新一次，
// 也不能把过期时间写坏（2026-10-02 事故正是写坏了这个字段：第 4 字段语义是毫秒，
// 却被写进了秒值，按毫秒解读即 1970 年）。
func expiretimeToMillis(expiretime int64, now time.Time) (int64, bool) {
	if expiretime <= 0 {
		return 0, false
	}
	const maxAhead = 10 * 365 * 24 * time.Hour
	ms := expiretime * expiretimeUnit
	t := time.UnixMilli(ms)
	if !t.After(now) || !t.Before(now.Add(maxAhead)) {
		return 0, false
	}
	return ms, true
}

// requestTokenRefresh 调用移动云官方刷新接口（XML 协议）
func requestTokenRefresh(ctx context.Context, token, account string) (newToken string, expireMillis int64, err error) {
	body := "<root><token>" + token + "</token><account>" + account +
		"</account><clienttype>656</clienttype></root>"

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenRefreshURL, strings.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	req.Header.Set("Content-Type", "application/xml")

	resp, err := newHTTPClient().Do(req)
	if err != nil {
		return "", 0, fmt.Errorf("token refresh request failed: %w", err)
	}
	defer resp.Body.Close()

	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return "", 0, fmt.Errorf("read token refresh response failed: %w", err)
	}

	var parsed RefreshTokenResp
	if err := xml.Unmarshal(raw, &parsed); err != nil {
		return "", 0, fmt.Errorf("parse token refresh response failed: %w", err)
	}
	// return == "0" 表示成功（移动云用字符串比较）
	if parsed.Return != "0" {
		msg := parsed.Desc
		if msg == "" {
			msg = fmt.Sprintf("return=%s", parsed.Return)
		}
		return "", 0, fmt.Errorf("token refresh failed: %s", msg)
	}
	if parsed.Token == "" {
		return "", 0, errors.New("token refresh returned empty token")
	}
	return parsed.Token, parsed.ExpireTime, nil
}

// encodeURIComponent 编码为移动云签名所需的 form 风格（空格转 %20，非 +）
func encodeURIComponent(s string) string {
	encoded := url.QueryEscape(s)
	// QueryEscape 会把空格编成 '+'，移动云签名要求 %20
	return strings.ReplaceAll(encoded, "+", "%20")
}

// calSign 计算移动云请求签名 mcloud-sign
//
// 步骤（OpenList util.go:calSign）：
//  1. body 做 URI 编码后按字符逐个排序再拼接（因此顺序被打乱）
//  2. 结果 base64
//  3. md5(上一步) + md5(ts + ":" + randStr)
//  4. 再 md5 并转大写
func calSign(body, ts, randStr string) string {
	encoded := encodeURIComponent(body)
	chars := strings.Split(encoded, "")
	sort.Strings(chars)
	sorted := strings.Join(chars, "")
	sorted = base64.StdEncoding.EncodeToString([]byte(sorted))

	res := md5Hex(sorted) + md5Hex(ts+":"+randStr)
	return strings.ToUpper(md5Hex(res))
}

// md5Hex 返回 MD5 十六进制小写
func md5Hex(s string) string {
	sum := md5.Sum([]byte(s))
	return hex.EncodeToString(sum[:])
}

// randomString 生成指定长度的随机字符串（签名用）
func randomString(n int) string {
	const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789"
	b := make([]byte, n)
	for i := range b {
		b[i] = letters[rand.Intn(len(letters))]
	}
	return string(b)
}

// marshalJSON 序列化请求体（签名与实际发送的 body 必须完全一致）
func marshalJSON(v any) ([]byte, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

// bodyForSign 确保 body 为 JSON 字节并返回字符串形式（nil body 视为 "{}"）
func bodyForSign(raw []byte) string {
	if len(raw) == 0 {
		return "{}"
	}
	return string(raw)
}

// xmlEscape 转义 XML 特殊字符（刷新接口请求体拼装用）
func xmlEscape(s string) string {
	var buf bytes.Buffer
	xml.EscapeText(&buf, []byte(s))
	return buf.String()
}

// persistAuthorization 把刷新后的 Authorization 写回内存配置并持久化
func (d *Yun139Driver) persistAuthorization(newAuthorization string) {
	d.Config.Authorization = utils.StringPtr(newAuthorization)
	d.persistAuthorizationIfPossible()
}

// persistAuthorizationIfPossible 写回配置；persister 未注入时记待补写
// （构造期 warmup 可能已刷新 Authorization，那会儿 persister 还没注入）
func (d *Yun139Driver) persistAuthorizationIfPossible() {
	if d.configPersister == nil || d.Orm == nil || d.Orm.Id == nil {
		d.pendingPersist.Store(true)
		return
	}
	payload, err := json.Marshal(d.Config)
	if err != nil {
		llog.L().Errorf("yun139 marshal config failed: %v", err)
		d.pendingPersist.Store(true)
		return
	}
	if err := d.configPersister.UpdateConfig(*d.Orm.Id, string(payload)); err != nil {
		llog.L().Errorf("yun139 persist authorization failed: %v", err)
		d.pendingPersist.Store(true)
		return
	}
	d.pendingPersist.Store(false)
}
