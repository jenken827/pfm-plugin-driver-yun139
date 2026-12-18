package yun139

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
)

// fakeNode 假服务器上的节点
type fakeNode struct {
	id       string
	name     string
	parentID string
	isDir    bool
	content  []byte
	deleted  bool
}

// fake139 是移动云个人云的本地假实现
type fake139 struct {
	mu sync.Mutex

	baseURL string
	seq     int
	nodes   map[string]*fakeNode
	// parts: fileID → partNumber → 内容
	parts map[string]map[int][]byte

	// refreshReturn 控制 authTokenRefresh 的 return 值（"0" 为成功）
	refreshReturn string
	// refreshToken 刷新接口返回的新 token
	refreshToken string
	// refreshExpireRaw 非 0 时作为 expiretime 原样返回（用于测试单位自适应；
	// 0 表示默认返回"30 天后的毫秒时间戳"）
	refreshExpireRaw int64
	refreshCalls     int
	// lastRefreshToken 记录刷新时提交的 token
	lastRefreshToken string

	// routePolicyEmpty 为 true 时路由策略不返回 personal 条目
	routePolicyEmpty bool

	// completeCalls 记录 complete 被调用次数
	completeCalls int
	deleted       []string

	// forceAuthError 为 true 时首个 API 请求返回鉴权失败
	forceAuthError bool
	apiCalls       int

	requireAuthHeader bool
}

func newFake139() *fake139 {
	return &fake139{
		nodes:         map[string]*fakeNode{},
		parts:         map[string]map[int][]byte{},
		refreshReturn: "0",
		refreshToken:  "token-refreshed",
	}
}

func (f *fake139) start(t *testing.T) func() {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(f.route))
	oldCloud := personalCloudHost
	oldRefresh := tokenRefreshURL
	oldRoute := routePolicyURL
	f.baseURL = srv.URL
	personalCloudHost = srv.URL + "/hierarchy"
	tokenRefreshURL = srv.URL + "/refresh"
	// 路由查询也指向假服务器，避免测试打到真实接口
	routePolicyURL = srv.URL + "/qryRoutePolicy"
	return func() {
		personalCloudHost = oldCloud
		tokenRefreshURL = oldRefresh
		routePolicyURL = oldRoute
		srv.Close()
	}
}

func (f *fake139) newID() string {
	f.seq++
	return fmt.Sprintf("f-%d", f.seq)
}

func (f *fake139) route(w http.ResponseWriter, r *http.Request) {
	switch {
	case strings.HasSuffix(r.URL.Path, "/refresh"):
		f.handleRefresh(w, r)
	case strings.HasSuffix(r.URL.Path, "/qryRoutePolicy"):
		// 路由策略：返回个人云 API 主机（指向本假服务器）
		list := []map[string]any{
			{"modName": "personal", "httpsUrl": f.baseURL + "/hierarchy"},
		}
		if f.routePolicyEmpty {
			list = []map[string]any{{"modName": "group", "httpsUrl": f.baseURL}}
		}
		f.writeJSON(w, map[string]any{
			"success": true,
			"data":    map[string]any{"routePolicyList": list},
		})
	case strings.HasPrefix(r.URL.Path, "/upload/"): // 分片直传
		f.handlePartPut(w, r)
	case strings.HasPrefix(r.URL.Path, "/download/"):
		f.handleDownload(w, r)
	case strings.HasSuffix(r.URL.Path, endpointList):
		f.guardAuth(w, r, f.handleList)
	case strings.HasSuffix(r.URL.Path, endpointCreate):
		f.guardAuth(w, r, f.handleCreate)
	case strings.HasSuffix(r.URL.Path, endpointGetUploadUrl):
		f.guardAuth(w, r, f.handleGetUploadURL)
	case strings.HasSuffix(r.URL.Path, endpointComplete):
		f.guardAuth(w, r, f.handleComplete)
	case strings.HasSuffix(r.URL.Path, endpointGetDownloadUrl):
		f.guardAuth(w, r, f.handleGetDownloadURL)
	case strings.HasSuffix(r.URL.Path, "/recyclebin/batchTrash"):
		f.guardAuth(w, r, f.handleTrash)
	case strings.HasSuffix(r.URL.Path, "/file/trash"):
		// 旧端点已下线：真实服务返回 HTTP 404 + 误导性的 04000005「认证失败」
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"success": false, "code": "04000005", "message": "认证失败", "data": nil,
		})
	default:
		http.NotFound(w, r)
	}
}

func (f *fake139) writeJSON(w http.ResponseWriter, v map[string]any) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(v)
}

func (f *fake139) ok(w http.ResponseWriter, data map[string]any) {
	resp := map[string]any{"success": true}
	for k, v := range data {
		resp[k] = v
	}
	f.writeJSON(w, resp)
}

func (f *fake139) fail(w http.ResponseWriter, code, desc string) {
	f.writeJSON(w, map[string]any{"success": false, "code": code, "desc": desc})
}

// guardAuth 校验 Authorization 头存在（移动云要求 Basic <base64>）
func (f *fake139) guardAuth(w http.ResponseWriter, r *http.Request, h func(http.ResponseWriter, *http.Request)) {
	if f.requireAuthHeader {
		auth := r.Header.Get("Authorization")
		if !strings.HasPrefix(auth, "Basic ") {
			f.fail(w, "AUTH_MISSING", "authorization required")
			return
		}
	}
	f.mu.Lock()
	f.apiCalls++
	if f.forceAuthError {
		f.forceAuthError = false
		f.mu.Unlock()
		f.fail(w, "TOKEN_EXPIRED", "token expired")
		return
	}
	f.mu.Unlock()
	h(w, r)
}

func (f *fake139) handleRefresh(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.refreshCalls++
	f.lastRefreshToken = extractXMLField(string(body), "token")
	ret := f.refreshReturn
	token := f.refreshToken
	expire := f.refreshExpireRaw
	f.mu.Unlock()

	if expire == 0 {
		// 默认模拟真实接口：expiretime 以「秒」返回（见 expiretimeUnit）
		expire = time.Now().Add(30 * 24 * time.Hour).Unix()
	}
	w.Header().Set("Content-Type", "application/xml")
	if ret != "0" {
		_, _ = fmt.Fprintf(w, "<root><return>%s</return><desc>refresh rejected</desc></root>", ret)
		return
	}
	_, _ = fmt.Fprintf(w,
		"<root><return>0</return><token>%s</token><expiretime>%d</expiretime></root>",
		token, expire)
}

// extractXMLField 从极简 XML 中取字段值（测试辅助）
func extractXMLField(xml, name string) string {
	open := "<" + name + ">"
	closeTag := "</" + name + ">"
	start := strings.Index(xml, open)
	if start < 0 {
		return ""
	}
	rest := xml[start+len(open):]
	end := strings.Index(rest, closeTag)
	if end < 0 {
		return ""
	}
	return rest[:end]
}

func (f *fake139) handlePartPut(w http.ResponseWriter, r *http.Request) {
	// URL: /upload/<fileID>/<partNumber>
	segments := strings.Split(strings.TrimPrefix(r.URL.Path, "/upload/"), "/")
	if len(segments) != 2 {
		http.Error(w, "bad upload path", http.StatusBadRequest)
		return
	}
	fileID := segments[0]
	partNo, _ := strconv.Atoi(segments[1])
	data, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, "read failed", http.StatusBadRequest)
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.parts[fileID] == nil {
		f.parts[fileID] = map[int][]byte{}
	}
	f.parts[fileID][partNo] = data
	w.WriteHeader(http.StatusOK)
}

func (f *fake139) handleDownload(w http.ResponseWriter, r *http.Request) {
	fileID := strings.TrimPrefix(r.URL.Path, "/download/")
	f.mu.Lock()
	n, ok := f.nodes[fileID]
	f.mu.Unlock()
	if !ok {
		http.NotFound(w, r)
		return
	}
	data := n.content
	if rangeHeader := r.Header.Get("Range"); strings.HasPrefix(rangeHeader, "bytes=") {
		var start int64
		fmt.Sscanf(rangeHeader, "bytes=%d-", &start)
		if start > int64(len(data)) {
			start = int64(len(data))
		}
		w.Header().Set("Content-Range",
			fmt.Sprintf("bytes %d-%d/%d", start, len(data)-1, len(data)))
		w.WriteHeader(http.StatusPartialContent)
		_, _ = w.Write(data[start:])
		return
	}
	_, _ = w.Write(data)
}

func (f *fake139) handleList(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ParentFileID string `json:"parentFileId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	defer f.mu.Unlock()

	items := []map[string]any{}
	for _, n := range f.nodes {
		if n.parentID != body.ParentFileID || n.deleted {
			continue
		}
		typ := "file"
		if n.isDir {
			typ = "folder"
		}
		items = append(items, map[string]any{
			"fileId":       n.id,
			"name":         n.name,
			"size":         len(n.content),
			"type":         typ,
			"parentFileId": n.parentID,
		})
	}
	f.ok(w, map[string]any{
		"data": map[string]any{"items": items, "nextPageCursor": ""},
	})
}

func (f *fake139) handleCreate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		ParentFileID   string `json:"parentFileId"`
		Name           string `json:"name"`
		Type           string `json:"type"`
		Size           int64  `json:"size"`
		FileRenameMode string `json:"fileRenameMode"`
		PartInfos      []struct {
			PartNumber int   `json:"partNumber"`
			PartSize   int64 `json:"partSize"`
		} `json:"partInfos"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		f.fail(w, "BAD_REQUEST", "bad body")
		return
	}

	f.mu.Lock()
	defer f.mu.Unlock()

	// 目录创建。
	// 真实接口对 folder 类型只接受 force_rename，传 auto_rename 会返回
	// code=04000002「目录类型不支持当前命名模式」，这里如实复现该约束，
	// 避免实现回退成 auto_rename 时测试仍然全绿。
	if body.Type == "folder" {
		if body.FileRenameMode != folderRenameMode {
			f.fail(w, "04000002", "目录类型不支持当前命名模式")
			return
		}
		id := f.newID()
		f.nodes[id] = &fakeNode{id: id, name: body.Name, parentID: body.ParentFileID, isDir: true}
		f.ok(w, map[string]any{"data": map[string]any{"fileId": id, "fileName": body.Name}})
		return
	}

	// 文件创建：返回每个分片的直传地址
	id := f.newID()
	parts := []map[string]any{}
	for _, p := range body.PartInfos {
		parts = append(parts, map[string]any{
			"partNumber": p.PartNumber,
			"uploadUrl":  fmt.Sprintf("%s/upload/%s/%d", f.baseURL, id, p.PartNumber),
		})
	}
	f.ok(w, map[string]any{
		"data": map[string]any{
			"fileId":      id,
			"fileName":    body.Name,
			"uploadId":    "upload-1",
			"exist":       false,
			"rapidUpload": false,
			"partInfos":   parts,
		},
	})
}

func (f *fake139) handleGetUploadURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileID    string `json:"fileId"`
		UploadID  string `json:"uploadId"`
		PartInfos []struct {
			PartNumber int `json:"partNumber"`
		} `json:"partInfos"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	defer f.mu.Unlock()
	parts := []map[string]any{}
	for _, p := range body.PartInfos {
		parts = append(parts, map[string]any{
			"partNumber": p.PartNumber,
			"uploadUrl":  fmt.Sprintf("%s/upload/%s/%d", f.baseURL, body.FileID, p.PartNumber),
		})
	}
	f.ok(w, map[string]any{
		"data": map[string]any{"fileId": body.FileID, "uploadId": body.UploadID, "partInfos": parts},
	})
}

func (f *fake139) handleComplete(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileID string `json:"fileId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)

	f.mu.Lock()
	defer f.mu.Unlock()
	f.completeCalls++

	// 按分片号合并
	got := f.parts[body.FileID]
	var merged []byte
	for i := 1; i <= len(got); i++ {
		merged = append(merged, got[i]...)
	}
	n, ok := f.nodes[body.FileID]
	if !ok {
		n = &fakeNode{id: body.FileID}
		f.nodes[body.FileID] = n
	}
	n.content = merged
	f.ok(w, map[string]any{"data": map[string]any{"fileId": body.FileID}})
}

func (f *fake139) handleGetDownloadURL(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileID string `json:"fileId"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.ok(w, map[string]any{
		"data": map[string]any{"url": fmt.Sprintf("%s/download/%s", f.baseURL, body.FileID)},
	})
}

func (f *fake139) handleTrash(w http.ResponseWriter, r *http.Request) {
	var body struct {
		FileIDs []string `json:"fileIds"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	if len(body.FileIDs) == 0 {
		f.fail(w, "04000002", "文件或文件夹id不能为空")
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range body.FileIDs {
		f.deleted = append(f.deleted, id)
		if n, ok := f.nodes[id]; ok {
			n.deleted = true
		}
	}
	f.ok(w, nil)
}

// makeAuthorization 构造测试用 Authorization（base64("key:acct:token|a|b|expire")）
func makeAuthorization(token string, expire time.Time) string {
	exp := strconv.FormatInt(expire.UnixMilli(), 10)
	raw := "encryptKey:acct-user:" + token + "|f1|f2|" + exp
	return base64.StdEncoding.EncodeToString([]byte(raw))
}

// newTestDriver 构造指向假服务器的驱动
func newTestDriver(authorization string, thread int) *Yun139Driver {
	return &Yun139Driver{
		Config: &Config{
			Authorization: authorization,
			RootID:        "/",
		},
		ProviderConfig: types.ProviderConfig{},
		refresher:      &tokenRefresher{authorization: authorization},
		uploadThread:   thread,
		client:         newHTTPClient(),
	}
}

// TestUploadDownloadDelete 端到端：解析 Authorization → 建年/月目录 →
// 分片上传 → complete → Range 读 → 回收站删除
func TestUploadDownloadDelete(t *testing.T) {
	fake := newFake139()
	fake.requireAuthHeader = true
	cleanup := fake.start(t)
	defer cleanup()

	// 有效期充足（30 天）→ 不触发刷新
	auth := makeAuthorization("token-initial", time.Now().Add(30*24*time.Hour))
	d := newTestDriver(auth, 4)

	if err := d.warmup(); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	if fake.refreshCalls != 0 {
		t.Errorf("should not refresh when token is fresh, got %d refresh calls", fake.refreshCalls)
	}

	content := []byte("hello-yun139-driver-integration-test-payload-0123456789")
	srcPath := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(srcPath, content, 0o600); err != nil {
		t.Fatalf("write source failed: %v", err)
	}

	refs, err := d.Upload(context.Background(), types.UploadSource{
		TempPath: srcPath, FileName: "test.txt", FileSize: uint64(len(content)),
	}, types.UploadOptions{})
	if err != nil {
		t.Fatalf("upload failed: %v", err)
	}
	if len(refs) != 1 {
		t.Fatalf("expected 1 ref, got %d", len(refs))
	}
	ref := refs[0]
	// 物理文件名按 pfm 约定重命名为 原名_随机_时间戳.扩展名，
	// 目录为当前年/月（不硬编码月份，避免跨月失败）
	now := time.Now()
	wantPrefix := fmt.Sprintf("/%04d/%02d/test_", now.Year(), int(now.Month()))
	if !strings.HasPrefix(ref.Path, wantPrefix) {
		t.Errorf("ref.Path = %q, want prefix %q", ref.Path, wantPrefix)
	}
	if !strings.HasSuffix(ref.Path, ".txt") {
		t.Errorf("ref.Path should end with .txt, got %q", ref.Path)
	}
	if ref.Size != uint64(len(content)) {
		t.Errorf("ref.Size = %d, want %d", ref.Size, len(content))
	}
	if fake.completeCalls != 1 {
		t.Errorf("complete called %d times, want 1", fake.completeCalls)
	}

	// 读回
	rc, err := d.Open(context.Background(), []types.FileRef{ref}, types.OpenOptions{})
	if err != nil {
		t.Fatalf("open failed: %v", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil {
		t.Fatalf("read failed: %v", err)
	}
	if string(got) != string(content) {
		t.Errorf("content mismatch:\n got %q\nwant %q", got, content)
	}

	// Range 读
	offset := int64(10)
	chunkRC, err := d.OpenChunk(context.Background(), ref, offset)
	if err != nil {
		t.Fatalf("open chunk failed: %v", err)
	}
	tail, err := io.ReadAll(chunkRC)
	chunkRC.Close()
	if err != nil {
		t.Fatalf("read chunk failed: %v", err)
	}
	if string(tail) != string(content[offset:]) {
		t.Errorf("chunk mismatch:\n got %q\nwant %q", tail, content[offset:])
	}

	// 删除
	results, err := d.BatchDelete(context.Background(), []types.FileRef{
		{LocationID: 5, ProviderFileID: ref.ProviderFileID, Path: ref.Path},
	})
	if err != nil {
		t.Fatalf("batch delete failed: %v", err)
	}
	if len(results) != 1 || !results[0].Success {
		t.Fatalf("delete results = %+v, want 1 success", results)
	}
	if len(fake.deleted) != 1 || fake.deleted[0] != ref.ProviderFileID {
		t.Errorf("deleted = %v, want [%s]", fake.deleted, ref.ProviderFileID)
	}
}

// TestAutoRefreshWhenNearExpiry 剩余有效期 ≤15 天时应自动调用刷新接口并用新 token
func TestAutoRefreshWhenNearExpiry(t *testing.T) {
	fake := newFake139()
	cleanup := fake.start(t)
	defer cleanup()

	// 剩余 10 天 → 需要刷新
	auth := makeAuthorization("token-old", time.Now().Add(10*24*time.Hour))
	d := newTestDriver(auth, 3)

	if err := d.warmup(); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	if fake.refreshCalls != 1 {
		t.Errorf("refresh called %d times, want 1", fake.refreshCalls)
	}
	// 刷新接口提交的是整个第三段（含 "|f1|f2|expire"），与 OpenList util.go:154 一致
	if !strings.HasPrefix(fake.lastRefreshToken, "token-old|") {
		t.Errorf("submitted token = %q, want it to be the full third segment starting with token-old|",
			fake.lastRefreshToken)
	}
	// 内存中应换成新 token
	newAuth, err := d.currentAuthorization()
	if err != nil {
		t.Fatalf("currentAuthorization failed: %v", err)
	}
	info, err := parseAuthorization(newAuth)
	if err != nil {
		t.Fatalf("parse renewed authorization failed: %v", err)
	}
	if !strings.HasPrefix(info.token, "token-refreshed") {
		t.Errorf("token = %q, want it to start with token-refreshed", info.token)
	}
	if info.account != "acct-user" {
		t.Errorf("account = %q, want acct-user (must be preserved)", info.account)
	}
}

// TestRefreshWithSecondUnitExpiretime 回归：接口 expiretime 以「秒」返回时，
// 续期结果必须仍然可用——第三段第 4 字段语义是毫秒，不能被写成秒值。
// 2026-10-02 事故：cron 续期"成功"后该字段被写成 expiretime 的秒值，
// 按毫秒解读即 1970 年 → 此后所有请求都判定"授权已过期"，驱动无法自愈。
func TestRefreshWithSecondUnitExpiretime(t *testing.T) {
	fake := newFake139()
	fake.refreshExpireRaw = time.Now().Add(30 * 24 * time.Hour).Unix() // 秒
	cleanup := fake.start(t)
	defer cleanup()

	// 剩余 10 天 → 触发续期
	auth := makeAuthorization("token-old", time.Now().Add(10*24*time.Hour))
	d := newTestDriver(auth, 3)

	// warmup 内部会在续期后再列一次根目录，过期时间被写坏时这里就会失败
	if err := d.warmup(); err != nil {
		t.Fatalf("warmup failed after refresh: %v", err)
	}

	renewed, err := d.currentAuthorization()
	if err != nil {
		t.Fatalf("currentAuthorization failed: %v", err)
	}
	info, err := parseAuthorization(renewed)
	if err != nil {
		t.Fatalf("parse renewed authorization failed: %v", err)
	}
	if !time.UnixMilli(info.expiration).After(time.Now()) {
		t.Fatalf("expiration = %s, want a future time (expiretime unit must be normalized)",
			time.UnixMilli(info.expiration))
	}
	// 续期后不应再判定需要刷新，否则每个请求都会打刷新接口
	if needsRefresh(info, time.Now()) {
		t.Errorf("renewed authorization still needs refresh: expiration = %s",
			time.UnixMilli(info.expiration))
	}
}

// TestRefreshKeepsServerSegmentExpiry 回归：响应 token 已是完整第三段时，
// 必须原样采用它自带的过期时间，不能再被单位未知的 expiretime 覆盖。
// 参考实现 OpenList（drivers/139/util.go）直接 base64(key:account:resp.Token)，忽略 expiretime。
func TestRefreshKeepsServerSegmentExpiry(t *testing.T) {
	fake := newFake139()
	serverExpiry := time.Now().Add(45 * 24 * time.Hour)
	fake.refreshToken = fmt.Sprintf("token-new|1|RCS|%d|sig-new", serverExpiry.UnixMilli())
	// 单位不明的 expiretime：30 天"时长"（秒），不是时间戳，两种解释都不合理
	fake.refreshExpireRaw = 30 * 24 * 3600
	cleanup := fake.start(t)
	defer cleanup()

	auth := makeAuthorization("token-old", time.Now().Add(10*24*time.Hour))
	d := newTestDriver(auth, 3)
	if err := d.warmup(); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}

	renewed, err := d.currentAuthorization()
	if err != nil {
		t.Fatalf("currentAuthorization failed: %v", err)
	}
	info, err := parseAuthorization(renewed)
	if err != nil {
		t.Fatalf("parse renewed authorization failed: %v", err)
	}
	if info.token != fake.refreshToken {
		t.Errorf("token segment = %q, want server segment preserved verbatim %q",
			info.token, fake.refreshToken)
	}
	if info.expiration != serverExpiry.UnixMilli() {
		t.Errorf("expiration = %d (%s), want %d (%s)",
			info.expiration, time.UnixMilli(info.expiration),
			serverExpiry.UnixMilli(), serverExpiry)
	}
}

// TestRenewedTokenSegmentNeverShortensExpiry 关键不变式：过期时间绝不被改早
// （expiretime 按秒换算，见 expiretimeUnit）
func TestRenewedTokenSegmentNeverShortensExpiry(t *testing.T) {
	now := time.Now()
	future := now.Add(30 * 24 * time.Hour).UnixMilli()
	old := fmt.Sprintf("tok|1|RCS|%d|sig", future)

	// expiretime 未给 → 保持原值
	if got := renewedTokenSegment(old, "tok", 0, now); got != old {
		t.Errorf("expiretime=0: got %q, want unchanged %q", got, old)
	}
	// expiretime 更早 → 保持原值（绝不改早）
	earlier := now.Add(time.Hour).Unix() // 秒
	if got := renewedTokenSegment(old, "tok", earlier, now); got != old {
		t.Errorf("earlier expiretime: got %q, want unchanged %q", got, old)
	}
	// expiretime 更晚 → 更新（秒 → 毫秒）
	later := now.Add(60 * 24 * time.Hour).Unix() // 秒
	want := fmt.Sprintf("tok|1|RCS|%d|sig", later*expiretimeUnit)
	if got := renewedTokenSegment(old, "tok", later, now); got != want {
		t.Errorf("later expiretime: got %q, want %q", got, want)
	}
	// 第 4 字段已被写坏成 1970（事故现场）→ 用换算后的 expiretime 修回来
	broken := "tok|1|RCS|1793323585|sig"
	if got := renewedTokenSegment(broken, "tok", later, now); got != want {
		t.Errorf("broken segment: got %q, want %q", got, want)
	}
}

// TestExpiretimeToMillis expiretime 按秒换算，并拒绝不合理的值
func TestExpiretimeToMillis(t *testing.T) {
	now := time.Now()
	target := now.Add(30 * 24 * time.Hour)

	cases := []struct {
		name string
		in   int64
		want int64
		ok   bool
	}{
		{"秒时间戳", target.Unix(), target.Unix() * expiretimeUnit, true},
		{"时长(秒)不是时间戳", 30 * 24 * 3600, 0, false},
		{"0 表示未给", 0, 0, false},
		{"负数", -1, 0, false},
		{"太远(超过 10 年)", now.AddDate(20, 0, 0).Unix(), 0, false},
		{"毫秒值被按秒解读→远超窗口，拒绝", target.UnixMilli(), 0, false},
	}
	for _, c := range cases {
		got, ok := expiretimeToMillis(c.in, now)
		if ok != c.ok {
			t.Errorf("%s: ok = %v, want %v", c.name, ok, c.ok)
			continue
		}
		if ok && got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

// TestExpiredAuthorizationFails 已过期时必须明确报错，不尝试刷新
func TestExpiredAuthorizationFails(t *testing.T) {
	fake := newFake139()
	cleanup := fake.start(t)
	defer cleanup()

	auth := makeAuthorization("token-expired", time.Now().Add(-time.Hour))
	d := newTestDriver(auth, 3)

	err := d.warmup()
	if err == nil {
		t.Fatal("expected error for expired authorization")
	}
	if !strings.Contains(err.Error(), "authorization has expired") &&
		!strings.Contains(err.Error(), "re-copy") {
		t.Errorf("error should tell user to re-copy, got: %v", err)
	}
	if fake.refreshCalls != 0 {
		t.Errorf("expired token should not hit refresh endpoint, got %d calls", fake.refreshCalls)
	}
}

// TestRefreshRejectionPropagates 刷新接口 return != "0" 时应报错并给出 desc
func TestRefreshRejectionPropagates(t *testing.T) {
	fake := newFake139()
	fake.refreshReturn = "10086"
	cleanup := fake.start(t)
	defer cleanup()

	auth := makeAuthorization("token-old", time.Now().Add(5*24*time.Hour))
	d := newTestDriver(auth, 3)

	err := d.warmup()
	if err == nil {
		t.Fatal("expected error when refresh is rejected")
	}
	if !strings.Contains(err.Error(), "refresh rejected") {
		t.Errorf("error should include server desc, got: %v", err)
	}
}

// TestAuthErrorTriggersRetryAndRefresh 接口返回鉴权失败时应强刷并重试
func TestAuthErrorTriggersRetryAndRefresh(t *testing.T) {
	fake := newFake139()
	cleanup := fake.start(t)
	defer cleanup()

	// 有效期充足，但服务端返回鉴权失败 → 触发 forceRefresh
	auth := makeAuthorization("token-stale", time.Now().Add(30*24*time.Hour))
	d := newTestDriver(auth, 3)
	fake.forceAuthError = true

	if err := d.warmup(); err != nil {
		t.Fatalf("warmup should recover after forced refresh, got %v", err)
	}
	if fake.refreshCalls != 1 {
		t.Errorf("refresh called %d times, want 1 (forced by auth error)", fake.refreshCalls)
	}
}

// TestParseAuthorization Authorization 解析的四种失败与正常路径
func TestParseAuthorization(t *testing.T) {
	// 正常
	auth := makeAuthorization("tok", time.Now().Add(24*time.Hour))
	info, err := parseAuthorization(auth)
	if err != nil {
		t.Fatalf("parse failed: %v", err)
	}
	if info.account != "acct-user" {
		t.Errorf("account = %q", info.account)
	}
	if info.encryptKey != "encryptKey" {
		t.Errorf("encryptKey = %q", info.encryptKey)
	}
	if !strings.HasPrefix(info.token, "tok") {
		t.Errorf("token = %q", info.token)
	}

	// 非 base64
	if _, err := parseAuthorization("!!!not-base64!!!"); err == nil {
		t.Error("expected error for invalid base64")
	}
	// base64 但段数不足
	if _, err := parseAuthorization(base64.StdEncoding.EncodeToString([]byte("a:b"))); err == nil {
		t.Error("expected error for too few segments")
	}
	// token 段 pipe 字段不足
	short := base64.StdEncoding.EncodeToString([]byte("k:acct:tok|f1|f2"))
	if _, err := parseAuthorization(short); err == nil {
		t.Error("expected error for too few pipe fields")
	}
	// expiration 非数字
	badExp := base64.StdEncoding.EncodeToString([]byte("k:acct:tok|f1|f2|notanumber"))
	if _, err := parseAuthorization(badExp); err == nil {
		t.Error("expected error for non-numeric expiration")
	}
}

// TestNeedsRefresh 刷新阈值判断（15 天）
func TestNeedsRefresh(t *testing.T) {
	cases := []struct {
		name string
		exp  time.Time
		want bool
	}{
		{"fresh 30 days", time.Now().Add(30 * 24 * time.Hour), false},
		{"fresh 16 days", time.Now().Add(16 * 24 * time.Hour), false},
		{"near 14 days", time.Now().Add(14 * 24 * time.Hour), true},
		{"near 1 day", time.Now().Add(24 * time.Hour), true},
		{"expired", time.Now().Add(-time.Hour), true},
	}
	for _, c := range cases {
		info := &authInfo{expiration: c.exp.UnixMilli()}
		if got := needsRefresh(info, time.Now()); got != c.want {
			t.Errorf("%s: needsRefresh = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCalSign 签名算法：确定性 + 与手工实现一致 + 32 位大写 hex
func TestCalSign(t *testing.T) {
	body := `{"parentFileId":"/","name":"a.txt"}`
	ts := "2026-09-30 12:00:00"
	randStr := "abcdefghijklmnop"

	sign := calSign(body, ts, randStr)
	if len(sign) != 32 {
		t.Errorf("sign length = %d, want 32", len(sign))
	}
	if sign != strings.ToUpper(sign) {
		t.Errorf("sign should be uppercase, got %q", sign)
	}
	// 同输入必须同输出
	if again := calSign(body, ts, randStr); again != sign {
		t.Error("sign must be deterministic")
	}
	// 换 ts 应改变签名
	if other := calSign(body, "2026-09-30 12:00:01", randStr); other == sign {
		t.Error("sign should change when ts changes")
	}

	// 与手工实现逐步对齐
	encoded := encodeURIComponent(body)
	chars := strings.Split(encoded, "")
	sortStrings(chars)
	sorted := base64.StdEncoding.EncodeToString([]byte(strings.Join(chars, "")))
	res := md5Hex(sorted) + md5Hex(ts+":"+randStr)
	want := strings.ToUpper(md5Hex(res))
	if sign != want {
		t.Errorf("sign = %q, want %q (manual computation)", sign, want)
	}
}

// sortStrings 排序辅助（sort.Strings 的本地别名，便于测试独立实现）
func sortStrings(s []string) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j] < s[j-1]; j-- {
			s[j], s[j-1] = s[j-1], s[j]
		}
	}
}

// TestEncodeURIComponent 空格应为 %20 而非 +
func TestEncodeURIComponent(t *testing.T) {
	got := encodeURIComponent("a b")
	if got != "a%20b" {
		t.Errorf("encodeURIComponent(%q) = %q, want a%%20b", "a b", got)
	}
}

// TestPartSizeFor 分片大小策略与自定义覆盖。
//
// 回归背景：曾自行编造 1MiB/2MiB/... 的阶梯表，使 3.3MB 文件被切成 4 片 1MiB，
// 移动云 create 返回 04000002「请求参数不合法」。真实策略见 OpenList
// getPartSize：默认 100MiB，>30GB 用 512MiB。
func TestPartSizeFor(t *testing.T) {
	const (
		mib100 = int64(100 * 1024 * 1024)
		mib512 = int64(512 * 1024 * 1024)
	)
	d := &Yun139Driver{}

	// 小文件（回归点：必须是 100MiB 单分片，而非 1MiB 多分片）
	if got := d.partSizeFor(3389359); got != mib100 {
		t.Errorf("partSizeFor(3.3MB) = %d, want 100MiB", got)
	}
	if got := d.partSizeFor(1024); got != mib100 {
		t.Errorf("partSizeFor(1KB) = %d, want 100MiB", got)
	}
	// 中等文件仍是 100MiB
	if got := d.partSizeFor(5 * 1024 * 1024 * 1024); got != mib100 {
		t.Errorf("partSizeFor(5GB) = %d, want 100MiB", got)
	}
	// >30GB 切到 512MiB
	if got := d.partSizeFor(31 * 1024 * 1024 * 1024); got != mib512 {
		t.Errorf("partSizeFor(31GB) = %d, want 512MiB", got)
	}
	// 边界：正好 30GB 仍是 100MiB
	if got := d.partSizeFor(30 * 1024 * 1024 * 1024); got != mib100 {
		t.Errorf("partSizeFor(30GB) = %d, want 100MiB", got)
	}
	// 自定义分片优先
	d.customPartSize = 5 * 1024 * 1024
	if got := d.partSizeFor(1024 * 1024 * 1024); got != 5*1024*1024 {
		t.Errorf("custom partSize not honored: %d", got)
	}
}

// TestBuildPartInfos 分片划分与偏移
func TestBuildPartInfos(t *testing.T) {
	// 10 字节，分片 4 字节 → 3 片（4,4,2）
	parts := buildPartInfos(10, 4)
	if len(parts) != 3 {
		t.Fatalf("part count = %d, want 3", len(parts))
	}
	want := []struct {
		number int
		size   int64
		offset int64
	}{
		{1, 4, 0},
		{2, 4, 4},
		{3, 2, 8},
	}
	for i, w := range want {
		if parts[i].PartNumber != w.number {
			t.Errorf("part[%d].PartNumber = %d, want %d", i, parts[i].PartNumber, w.number)
		}
		if parts[i].PartSize != w.size {
			t.Errorf("part[%d].PartSize = %d, want %d", i, parts[i].PartSize, w.size)
		}
		if parts[i].ParallelHashCtx.PartOffset != w.offset {
			t.Errorf("part[%d].PartOffset = %d, want %d",
				i, parts[i].ParallelHashCtx.PartOffset, w.offset)
		}
	}
	// 空文件 → 1 片
	if got := buildPartInfos(0, 4); len(got) != 1 {
		t.Errorf("empty file parts = %d, want 1", len(got))
	}
}

// TestParseUploadThread 并发数边界
func TestParseUploadThread(t *testing.T) {
	cases := map[string]int{"1": 1, "32": 32, "0": 3, "33": 3, "abc": 3, "": 3}
	for in, want := range cases {
		if got := parseUploadThread(in); got != want {
			t.Errorf("parseUploadThread(%q) = %d, want %d", in, got, want)
		}
	}
}

// TestPathHelpers 路径拼接与分段
func TestPathHelpers(t *testing.T) {
	joinCases := []struct{ base, name, want string }{
		{"/", "a.txt", "/a.txt"},
		{"/2026/09", "a.txt", "/2026/09/a.txt"},
		{"/2026/09/", "a.txt", "/2026/09/a.txt"},
	}
	for _, c := range joinCases {
		if got := pathJoin(c.base, c.name); got != c.want {
			t.Errorf("pathJoin(%q,%q) = %q, want %q", c.base, c.name, got, c.want)
		}
	}

	segCases := []struct {
		in   string
		want []string
	}{
		{"/2026/09", []string{"2026", "09"}},
		{"2026/09", []string{"2026", "09"}},
		{"/", nil},
	}
	for _, c := range segCases {
		got := splitPath(c.in)
		if len(got) != len(c.want) {
			t.Errorf("splitPath(%q) = %v, want %v", c.in, got, c.want)
			continue
		}
		for i := range got {
			if got[i] != c.want[i] {
				t.Errorf("splitPath(%q) = %v, want %v", c.in, got, c.want)
				break
			}
		}
	}
}

// TestMissingAuthorization 未配置 Authorization 时应明确报错
func TestMissingAuthorization(t *testing.T) {
	d := newTestDriver("", 3)
	if err := d.warmup(); err == nil {
		t.Fatal("expected error when authorization is empty")
	} else if !strings.Contains(err.Error(), "authorization is empty") &&
		!strings.Contains(err.Error(), "re-copy") {
		t.Errorf("unexpected error: %v", err)
	}
}

// TestCloudHostResolvedFromRoutePolicy 个人云 host 必须动态解析，不能硬编码。
//
// 回归背景：曾把 host 硬编码为 hierarchy.yun.139.com，该域名在公共 DNS 上返回
// NXDOMAIN，导致所有请求在 dial 阶段失败
// （dial tcp: lookup hierarchy.yun.139.com ... no such host）。
func TestCloudHostResolvedFromRoutePolicy(t *testing.T) {
	fake := newFake139()
	cleanup := fake.start(t)
	defer cleanup()

	auth := makeAuthorization("token-initial", time.Now().Add(30*24*time.Hour))
	d := newTestDriver(auth, 3)

	// 解析前不应有任何主机
	if d.host() != "" {
		t.Errorf("host should be empty before resolution, got %q", d.host())
	}
	// 解析前发请求应报明确错误，而不是发到空地址
	if _, _, err := d.sendOnce(context.Background(), http.MethodPost, endpointList, []byte("{}")); err == nil {
		t.Error("expected explicit error when host is unresolved")
	} else if !strings.Contains(err.Error(), "not resolved") {
		t.Errorf("unexpected error: %v", err)
	}

	if err := d.warmup(); err != nil {
		t.Fatalf("warmup failed: %v", err)
	}
	// 解析后 host 应来自路由策略响应
	if d.host() != fake.baseURL+"/hierarchy" {
		t.Errorf("host = %q, want %q", d.host(), fake.baseURL+"/hierarchy")
	}
	// 硬编码的死亡域名绝不能被使用
	if strings.Contains(d.host(), "hierarchy.yun.139.com") {
		t.Error("host must not be the hardcoded hierarchy.yun.139.com")
	}
}

// TestResolveCloudHostErrors 路由策略缺少 personal 条目时应报错
func TestResolveCloudHostErrors(t *testing.T) {
	fake := newFake139()
	fake.routePolicyEmpty = true
	cleanup := fake.start(t)
	defer cleanup()

	auth := makeAuthorization("token-initial", time.Now().Add(30*24*time.Hour))
	d := newTestDriver(auth, 3)
	if err := d.resolveCloudHost(context.Background()); err == nil {
		t.Fatal("expected error when personal entry is missing")
	} else if !strings.Contains(err.Error(), "no personal entry") {
		t.Errorf("unexpected error: %v", err)
	}
}

// ---- 定时巡检：条件刷新，不轮换仍然有效的 token ----

// makeAuthorizationForExpiry 构造 Authorization（第 4 字段是毫秒过期时间戳）
func makeAuthorizationForExpiry(expiry time.Time) string {
	segment := fmt.Sprintf("tok|field1|field2|%d|sig", expiry.UnixMilli())
	return base64.StdEncoding.EncodeToString([]byte("encryptKey:account:" + segment))
}

// TestPeriodicRefreshKeepsValidToken 定时巡检不得轮换仍然有效的 token
//
// 回归守门：cron 曾无条件 forceRefresh，把剩余有效期还有几十天的 token
// 每 12 小时轮换一次；服务端与命令行工具并行时还会互相覆盖 provider 配置。
func TestPeriodicRefreshKeepsValidToken(t *testing.T) {
	auth := makeAuthorizationForExpiry(time.Now().Add(30 * 24 * time.Hour))
	r := &tokenRefresher{authorization: auth, blockRefresh: true}

	renewed, err := r.refreshPeriodically(context.Background(), nil)
	if err != nil {
		t.Fatalf("剩余 30 天时巡检不应报错: %v", err)
	}
	if renewed {
		t.Error("剩余 30 天时巡检不应刷新 token")
	}
	if r.blockRefresh {
		t.Error("巡检应清掉上次失败留下的 blockRefresh")
	}
	if r.authorization != auth {
		t.Error("巡检不应改动 Authorization")
	}
}

// recordingPersister 记录配置持久化调用
type recordingPersister struct {
	calls int
	last  string
}

func (r *recordingPersister) UpdateConfig(_ uint32, configJSON string) error {
	r.calls++
	r.last = configJSON
	return nil
}

// TestPersistAuthorizationDefersUntilPersisterInjected 构造期刷新的 Authorization 不能丢
//
// 同阿里云：persister 在构造之后才注入，构造期 warmup 刷新的 Authorization
// 若直接丢弃，配置里会一直留着旧令牌。
func TestPersistAuthorizationDefersUntilPersisterInjected(t *testing.T) {
	p := &recordingPersister{}
	d := &Yun139Driver{
		Config:     &Config{Authorization: "old-auth"},
		providerID: 9,
	}

	d.persistAuthorization("new-auth")
	if p.calls != 0 {
		t.Fatalf("persister 未注入时不应写库，calls=%d", p.calls)
	}
	if !d.pendingPersist.Load() {
		t.Error("应标记待补写")
	}

	d.configPersister = p
	d.persistAuthorizationIfPossible()
	if p.calls != 1 {
		t.Fatalf("补写应调用一次，calls=%d", p.calls)
	}
	if !strings.Contains(p.last, "new-auth") {
		t.Errorf("持久化的配置不含新 Authorization: %s", p.last)
	}
	if d.pendingPersist.Load() {
		t.Error("写成功后应清掉待补写标记")
	}
}
