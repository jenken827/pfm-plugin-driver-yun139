package yun139

import (
	"context"
	"fmt"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
)

// 编译期断言：驱动改签名时在这里直接失败，而不是静默失去直链能力
var _ types.DirectLinker = (*Yun139Driver)(nil)

// DirectLink 实现 types.DirectLinker：返回移动云盘（新版个人云）的下载直链
//
// 与 OpenChunk 共用 getDownloadUrl。直链 URL 自包含鉴权，无额外请求头；
// 有效期接口未给出，置零让调用方按"尽快使用"处理。
func (d *Yun139Driver) DirectLink(ctx context.Context, ref types.FileRef) (*types.DirectLink, error) {
	if ref.ProviderFileID == "" {
		return nil, fmt.Errorf("provider_file_id is empty")
	}

	url, err := d.getDownloadURL(ctx, ref.ProviderFileID)
	if err != nil {
		return nil, err
	}

	return &types.DirectLink{
		URL:           url,
		SupportsRange: true,
	}, nil
}
