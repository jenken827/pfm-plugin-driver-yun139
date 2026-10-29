package yun139

import (
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk"
)

// Config 移动云盘驱动的配置
//
// 配置结构是驱动私有的数据定义：宿主只把 storage_providers.config 当作**不透明
// JSON 字符串**存取，不再为每个驱动维护一份 proto 消息。JSON 键名必须**逐字**
// 等于元数据里 ConfigField.Name（前端表单按字段名拼 JSON），驱动按下面的 tag 解析。
//
// 键名沿用旧版 proto 消息的 snake_case，已有 provider 落库的配置可以直接读。
type Config struct {
	// Authorization 从 yun.139.com 复制的 Authorization 头值（不含 Basic 前缀）。
	// 驱动会解析其中的 token 与过期时间，剩余有效期 ≤15 天时自动续期并回写。
	Authorization string `json:"authorization,omitempty"`
	// RootID 根目录 fileId（新版个人云根为 "/"）
	RootID string `json:"root_id,omitempty"`
	// CustomUploadPartSize 自定义分片大小（MB，0 表示按文件大小自动选择）
	CustomUploadPartSize sdk.FormNum `json:"custom_upload_part_size,omitempty"`
	// UploadThread 并发上传分片数（1-32）
	UploadThread sdk.FormNum `json:"upload_thread,omitempty"`
}
