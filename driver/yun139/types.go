package yun139

// 移动云盘（新版个人云 personal_new）API 端点与响应体。
// 参考实现：OpenList drivers/139（2026-09 版本）。
//
// 仅实现 personal_new：家庭云/群组云/分享挂载走的是另外几套 API 与端点，
// 与本驱动不兼容，未实现。

const (
	// endpointList 列目录
	endpointList = "/file/list"
	// endpointCreate 创建上传任务（返回分片直传地址）
	endpointCreate = "/file/create"
	// endpointGetUploadUrl 补取后续分片的直传地址（每批最多 100 片）
	endpointGetUploadUrl = "/file/getUploadUrl"
	// endpointComplete 合并分片完成上传
	endpointComplete = "/file/complete"
	// endpointGetDownloadUrl 取下载直链
	endpointGetDownloadUrl = "/file/getDownloadUrl"
	// endpointTrash 批量移入回收站（旧 /file/trash 已下线，返回 404 + 04000005）
	endpointTrash = "/recyclebin/batchTrash"
	// endpointDelete 彻底删除
	endpointDelete = "/file/delete"
)

// 删除方式
const (
	removeWayTrash  = "trash"
	removeWayDelete = "delete"
)

// 上传相关常量（取值同 OpenList）
const (
	// partURLBatchSize 单次 getUploadUrl 最多返回的分片数
	partURLBatchSize = 100

	// uploadFileNameModeAutoRename 上传文件时同名自动重命名
	uploadFileNameModeAutoRename = "auto_rename"

	// folderRenameMode 建目录时的命名模式。
	// 移动云对 folder 类型不接受 auto_rename（返回 04000002「目录类型不支持当前
	// 命名模式」），必须用 force_rename（OpenList driver.go:249 同此）。
	folderRenameMode = "force_rename"

	// contentHashAlgorithm 移动云要求声明哈希算法
	contentHashAlgorithm = "SHA256"
)

// BaseResp 移动云通用响应外层
type BaseResp struct {
	Success bool   `json:"success"`
	Code    string `json:"code"`
	Desc    string `json:"desc"`
	Message string `json:"message"`
}

// errMessage 优先取 desc（移动云习惯用 desc），回退 message
func (r BaseResp) errMessage() string {
	if r.Desc != "" {
		return r.Desc
	}
	return r.Message
}

// ParallelHashCtx 分片哈希上下文（移动云要求携带偏移）
type ParallelHashCtx struct {
	PartOffset int64 `json:"partOffset"`
}

// PartInfo 分片信息（create 请求用）
type PartInfo struct {
	PartNumber      int             `json:"partNumber"`
	PartSize        int64           `json:"partSize"`
	ParallelHashCtx ParallelHashCtx `json:"parallelHashCtx"`
}

// PersonalFileItem 个人云文件/目录条目
type PersonalFileItem struct {
	FileID      string `json:"fileId"`
	ParentID    string `json:"parentFileId"`
	Name        string `json:"name"`
	ContentType string `json:"contentType"`
	ContentHash string `json:"contentHash"`
	Size        int64  `json:"size"`
	Type        string `json:"type"` // file / folder
	CreatedAt   string `json:"createdAt"`
	UpdatedAt   string `json:"updatedAt"`
	Thumbnails  []struct {
		Style string `json:"style"`
		URL   string `json:"url"`
	} `json:"thumbnails"`
}

// IsDir 是否为目录
func (i PersonalFileItem) IsDir() bool {
	return i.Type == "folder"
}

// PersonalListResp 列目录响应（游标分页）
type PersonalListResp struct {
	BaseResp
	Data struct {
		Items          []PersonalFileItem `json:"items"`
		NextPageCursor string             `json:"nextPageCursor"`
	} `json:"data"`
}

// PersonalPartInfo 分片直传地址
type PersonalPartInfo struct {
	PartNumber int    `json:"partNumber"`
	UploadURL  string `json:"uploadUrl"`
}

// PersonalUploadResp create 响应
type PersonalUploadResp struct {
	BaseResp
	Data struct {
		FileID      string             `json:"fileId"`
		FileName    string             `json:"fileName"`
		PartInfos   []PersonalPartInfo `json:"partInfos"`
		Exist       bool               `json:"exist"`
		RapidUpload bool               `json:"rapidUpload"`
		UploadID    string             `json:"uploadId"`
	} `json:"data"`
}

// PersonalUploadURLResp getUploadUrl 响应
type PersonalUploadURLResp struct {
	BaseResp
	Data struct {
		FileID    string             `json:"fileId"`
		UploadID  string             `json:"uploadId"`
		PartInfos []PersonalPartInfo `json:"partInfos"`
	} `json:"data"`
}

// DownloadURLResp getDownloadUrl 响应
type DownloadURLResp struct {
	BaseResp
	Data struct {
		URL string `json:"url"`
	} `json:"data"`
	// 移动云部分接口把 url 放在顶层
	URL string `json:"url"`
}

// RefreshTokenResp authTokenRefresh 接口的 XML 响应
//
// Token 是**完整的第三段**（`<token>|<f1>|<f2>|<过期时间(毫秒)>|<签名>`），
// 权威的过期时间就在其中——OpenList 直接把它整体作为第三段使用。
// ExpireTime 无官方单位约定（OpenList 声明为 int32 且不使用），本驱动**按秒**处理，
// 经 expiretimeToMillis 换算后才可写入第三段的毫秒字段。
type RefreshTokenResp struct {
	XMLName     struct{} `xml:"root"`
	Return      string   `xml:"return"`
	Token       string   `xml:"token"`
	ExpireTime  int64    `xml:"expiretime"`
	AccessToken string   `xml:"accessToken"`
	Desc        string   `xml:"desc"`
}
