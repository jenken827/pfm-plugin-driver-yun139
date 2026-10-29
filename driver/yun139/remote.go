package yun139

import (
	"context"
	"fmt"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
)

var _ types.RemoteLister = (*Yun139Driver)(nil)

// RemoteRoot 实现 types.RemoteLister：pfm 在移动云盘上的逻辑根（由 root_id 映射）
func (d *Yun139Driver) RemoteRoot() string {
	return "/"
}

// resolveExistingDir 解析已存在目录的 fileId（缺目录直接报错，不创建）
func (d *Yun139Driver) resolveExistingDir(ctx context.Context, dir string) (string, error) {
	b := &dirBackend{d: d}
	cur := d.rootID()
	for _, seg := range splitPath(dir) {
		id, err := b.findChild(ctx, cur, seg)
		if err != nil {
			return "", err
		}
		if id == "" {
			return "", fmt.Errorf("目录不存在: %s", dir)
		}
		cur = id
	}
	return cur, nil
}

// ListRemote 实现 types.RemoteLister：列出移动云盘目录下的直接子项
func (d *Yun139Driver) ListRemote(ctx context.Context, dir string) ([]types.RemoteEntry, error) {
	dirID, err := d.resolveExistingDir(ctx, dir)
	if err != nil {
		return nil, err
	}
	items, err := d.listFiles(ctx, dirID)
	if err != nil {
		return nil, err
	}
	out := make([]types.RemoteEntry, 0, len(items))
	for _, item := range items {
		out = append(out, types.RemoteEntry{
			Path:  pathJoin(dir, item.Name),
			Name:  item.Name,
			ID:    item.FileID,
			IsDir: item.IsDir(),
			Size:  item.Size,
		})
	}
	return out, nil
}
