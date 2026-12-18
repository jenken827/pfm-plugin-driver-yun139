package yun139

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strings"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk/logx"
)

// dirBackend 把 AllocateUploadDir 的路径语义映射到移动云 fileId 树
type dirBackend struct {
	d *Yun139Driver
	// resolved 缓存 路径 → fileId
	resolved map[string]string
}

// List 实现 types.DirBackend
func (b *dirBackend) List(ctx context.Context, dir string) ([]types.DirEntry, error) {
	fileID, err := b.resolve(ctx, dir)
	if err != nil {
		return nil, err
	}
	items, err := b.d.listFiles(ctx, fileID)
	if err != nil {
		return nil, err
	}
	entries := make([]types.DirEntry, 0, len(items))
	for _, item := range items {
		entries = append(entries, types.DirEntry{Name: item.Name, IsDir: item.IsDir()})
	}
	return entries, nil
}

// Mkdir 实现 types.DirBackend
func (b *dirBackend) Mkdir(ctx context.Context, dir string) error {
	_, err := b.resolve(ctx, dir)
	return err
}

// resolve 解析路径对应的 fileId，缺失目录逐级创建
func (b *dirBackend) resolve(ctx context.Context, dir string) (string, error) {
	if b.resolved == nil {
		b.resolved = make(map[string]string)
	}
	if id, ok := b.resolved[dir]; ok {
		return id, nil
	}

	current := b.d.rootID()
	currentPath := "/"

	for _, seg := range splitPath(dir) {
		childPath := currentPath + seg
		if id, ok := b.resolved[childPath]; ok {
			current, currentPath = id, childPath
			continue
		}

		childID, err := b.findChild(ctx, current, seg)
		if err != nil {
			return "", err
		}
		if childID == "" {
			created, cErr := b.d.createFolder(ctx, current, seg)
			if cErr != nil {
				// 并发创建同名目录时重查一次
				childID, err = b.findChild(ctx, current, seg)
				if err != nil || childID == "" {
					return "", fmt.Errorf("create directory %s failed: %w", childPath, cErr)
				}
			} else {
				childID = created
			}
		}
		b.resolved[childPath] = childID
		current, currentPath = childID, childPath
	}
	return current, nil
}

// findChild 在父目录下按名称查找子项 fileId，不存在返回空串
func (b *dirBackend) findChild(ctx context.Context, parentFileID, name string) (string, error) {
	items, err := b.d.listFiles(ctx, parentFileID)
	if err != nil {
		return "", err
	}
	for _, item := range items {
		if item.Name == name {
			return item.FileID, nil
		}
	}
	return "", nil
}

// rootID 返回配置的根目录 fileId（新版个人云根为 "/"）
func (d *Yun139Driver) rootID() string {
	if d.Config != nil && d.Config.RootID != "" {
		return d.Config.RootID
	}
	return "/"
}

// createFolder 创建目录，返回新目录 fileId
//
// 注意 fileRenameMode 必须是 force_rename：移动云对 folder 类型不接受
// auto_rename，否则返回 code=04000002「目录类型不支持当前命名模式」
// （OpenList driver.go:249 建目录亦用 force_rename，上传文件才用 auto_rename）。
func (d *Yun139Driver) createFolder(ctx context.Context, parentFileID, name string) (string, error) {
	var resp PersonalUploadResp
	err := d.post(ctx, endpointCreate, map[string]any{
		"parentFileId":   parentFileID,
		"name":           name,
		"description":    "",
		"type":           "folder",
		"fileRenameMode": folderRenameMode,
	}, &resp)
	if err != nil {
		return "", err
	}
	if resp.Data.FileID == "" {
		return "", fmt.Errorf("create folder %s returned empty fileId", name)
	}
	return resp.Data.FileID, nil
}

// splitPath 拆分路径段（忽略空段与 "."）
func splitPath(p string) []string {
	var segments []string
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." {
			continue
		}
		segments = append(segments, seg)
	}
	return segments
}

// pathJoin 拼接路径（保留前导 /，与其它驱动一致）
func pathJoin(base, name string) string {
	base = strings.TrimSuffix(base, "/")
	if base == "" {
		return "/" + name
	}
	return base + "/" + name
}

// uploadFileRef 由 fileId/路径/大小组装 FileRef
func uploadFileRef(fileID, fullPath, name string, size int64) types.FileRef {
	return types.FileRef{
		ProviderFileID: fileID,
		Name:           name,
		Path:           fullPath,
		Size:           uint64(size),
		ChunkSize:      uint64(size),
	}
}

// Upload 上传文件（SHA256 秒传 + 分片直传）
func (d *Yun139Driver) Upload(ctx context.Context, src types.UploadSource,
	opt types.UploadOptions) ([]types.FileRef, error) {

	uploadFilePath, uploadName, encSize, err := types.PackToTempFile(src.TempPath, src.FileName, opt)
	if err != nil {
		return nil, err
	}
	if uploadFilePath != src.TempPath {
		defer os.Remove(uploadFilePath)
	}
	fileSize := int64(encSize)

	if fileSize < 1 {
		return nil, fmt.Errorf("yun139 does not allow empty files")
	}

	backend := &dirBackend{d: d}
	uploadDir, err := types.AllocateUploadDir(ctx, "/", backend)
	if err != nil {
		return nil, fmt.Errorf("allocate upload directory failed: %w", err)
	}
	dirFileID, err := backend.resolve(ctx, uploadDir)
	if err != nil {
		return nil, fmt.Errorf("resolve upload directory failed: %w", err)
	}
	fullPath := pathJoin(uploadDir, uploadName)

	file, err := os.Open(uploadFilePath)
	if err != nil {
		return nil, fmt.Errorf("open upload file failed: %w", err)
	}
	defer file.Close()

	refs, err := d.uploadFile(ctx, dirFileID, fullPath, uploadName, file, fileSize)
	if err != nil {
		return nil, err
	}

	logx.C(ctx).Infof("yun139 upload success: %s, file_id: %s, size: %d",
		uploadName, refs[0].ProviderFileID, fileSize)
	return refs, nil
}

// uploadFile 执行创建任务 + 分片上传 + 合并
func (d *Yun139Driver) uploadFile(ctx context.Context, dirFileID, fullPath, name string,
	file *os.File, fileSize int64) ([]types.FileRef, error) {

	// 移动云秒传依赖整文件 SHA256
	contentHash, err := computeSHA256(file)
	if err != nil {
		return nil, err
	}

	partSize := d.partSizeFor(fileSize)
	parts := buildPartInfos(fileSize, partSize)

	createResp, err := d.createUpload(ctx, dirFileID, name, contentHash, fileSize, parts)
	if err != nil {
		return nil, fmt.Errorf("create upload task failed: %w", err)
	}

	fileID := createResp.Data.FileID

	// exist=true：云端已有同名同内容文件（秒传命中），无需上传分片
	if createResp.Data.Exist {
		logx.C(ctx).Infof("yun139 rapid upload success (exist): %s, file_id: %s", name, fileID)
		return []types.FileRef{uploadFileRef(fileID, fullPath, name, fileSize)}, nil
	}

	// 无分片地址：通常意味着秒传直接成功
	if len(createResp.Data.PartInfos) == 0 {
		if fileID == "" {
			return nil, fmt.Errorf("create upload returned neither fileId nor partInfos")
		}
		logx.C(ctx).Infof("yun139 rapid upload success: %s, file_id: %s", name, fileID)
		return []types.FileRef{uploadFileRef(fileID, fullPath, name, fileSize)}, nil
	}

	// 上传首批分片
	if err := d.uploadPartInfos(ctx, createResp.Data.PartInfos, file, parts); err != nil {
		return nil, err
	}

	// 剩余分片：按批取地址后上传
	if len(parts) > partURLBatchSize {
		moreURLs, err := d.getMorePartURLs(ctx, fileID, createResp.Data.UploadID,
			parts[partURLBatchSize:], d.account())
		if err != nil {
			return nil, fmt.Errorf("get more part urls failed: %w", err)
		}
		if err := d.uploadPartInfos(ctx, moreURLs, file, parts); err != nil {
			return nil, err
		}
	}

	if err := d.completeUpload(ctx, fileID, createResp.Data.UploadID, contentHash); err != nil {
		return nil, fmt.Errorf("complete upload failed: %w", err)
	}

	return []types.FileRef{uploadFileRef(fileID, fullPath, name, fileSize)}, nil
}

// account 返回当前账号（补取分片地址时需要）
func (d *Yun139Driver) account() string {
	d.refresher.mu.Lock()
	defer d.refresher.mu.Unlock()
	return d.refresher.account
}

// Open 打开文件（支持分片合并与 Range 读取）
func (d *Yun139Driver) Open(ctx context.Context, refs []types.FileRef,
	opt types.OpenOptions) (types.ReadSeekCloser, error) {

	if len(refs) == 0 {
		return nil, fmt.Errorf("no file refs provided")
	}
	sort.Slice(refs, func(i, j int) bool {
		return refs[i].ChunkNumber < refs[j].ChunkNumber
	})
	return types.NewMultiChunkReader(ctx, d, refs, opt.Encryptor)
}

// OpenChunk 实现 types.ChunkOpener：取直链后用 HTTP Range 下载
func (d *Yun139Driver) OpenChunk(ctx context.Context, ref types.FileRef, offset int64) (io.ReadCloser, error) {
	if ref.ProviderFileID == "" {
		return nil, fmt.Errorf("provider_file_id is empty")
	}
	downloadURL, err := d.getDownloadURL(ctx, ref.ProviderFileID)
	if err != nil {
		return nil, fmt.Errorf("get download link failed: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, downloadURL, nil)
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}

	resp, err := d.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("download failed: %w", err)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusPartialContent {
		resp.Body.Close()
		return nil, fmt.Errorf("download failed: status=%d", resp.StatusCode)
	}

	// 服务端忽略 Range（返回 200）时手动丢弃前置字节
	if offset > 0 && resp.StatusCode == http.StatusOK {
		if _, err := io.CopyN(io.Discard, resp.Body, offset); err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("skip bytes failed: %w", err)
		}
	}
	return resp.Body, nil
}

// OpenChunkRangeSeek 实现 types.ChunkOpener：供加密文件解密使用
func (d *Yun139Driver) OpenChunkRangeSeek(ctx context.Context, ref types.FileRef) types.OpenRangeSeek {
	return func(ctx context.Context, offset, limit int64) (io.ReadCloser, error) {
		// 加密文件必须从头读，让上层 Decrypt 处理 seek
		rc, err := d.OpenChunk(ctx, ref, 0)
		if err != nil {
			return nil, err
		}
		if offset > 0 {
			if seeker, ok := rc.(io.Seeker); ok {
				if _, err := seeker.Seek(offset, io.SeekStart); err != nil {
					rc.Close()
					return nil, fmt.Errorf("seek failed: %w", err)
				}
			} else {
				if _, err := io.CopyN(io.Discard, rc, offset); err != nil {
					rc.Close()
					return nil, fmt.Errorf("skip bytes failed: %w", err)
				}
			}
		}
		if limit > 0 {
			return io.NopCloser(io.LimitReader(rc, limit)), nil
		}
		return rc, nil
	}
}

// BatchDelete 实现 types.BatchDeleter：逐个移入回收站
func (d *Yun139Driver) BatchDelete(ctx context.Context, refs []types.FileRef) ([]types.DeleteResult, error) {
	if len(refs) == 0 {
		return nil, nil
	}

	results := make([]types.DeleteResult, len(refs))
	indexed := make(map[string][]int, len(refs))
	order := make([]string, 0, len(refs))

	for i, ref := range refs {
		results[i] = types.DeleteResult{ID: ref.LocationID, Success: false}
		if ref.ProviderFileID == "" {
			results[i].Error = fmt.Errorf("provider_file_id is empty")
			continue
		}
		if _, ok := indexed[ref.ProviderFileID]; !ok {
			order = append(order, ref.ProviderFileID)
		}
		indexed[ref.ProviderFileID] = append(indexed[ref.ProviderFileID], i)
	}

	for _, fileID := range order {
		if err := d.removeFile(ctx, fileID); err != nil {
			logx.C(ctx).Errorf("yun139 delete file %s failed: %v", fileID, err)
			for _, i := range indexed[fileID] {
				results[i].Error = err
			}
			continue
		}
		for _, i := range indexed[fileID] {
			results[i].Success = true
		}
	}

	return results, nil
}

// removeFile 删除文件（移入回收站；接口只接受 fileIds 数组）
func (d *Yun139Driver) removeFile(ctx context.Context, fileID string) error {
	return d.post(ctx, endpointTrash, map[string]any{"fileIds": []string{fileID}}, nil)
}

// Close 实现 types.Closer：停止定时刷新。
// 由 internal/storage 的 closeAndDeleteStorage 在 provider 更新/删除/禁用时调用，
// 避免 provider 已停用但 cron 仍在后台刷新。
func (d *Yun139Driver) Close() {
	if d.cron != nil {
		d.cron.Stop()
		d.cron = nil
	}
}
