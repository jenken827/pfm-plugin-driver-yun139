package yun139

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"strconv"
	"sync"

	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk/logx"
)

// partSizeFor 按文件大小选择分片大小。
//
// 严格对齐 OpenList getPartSize（driver.go:677-686）：默认 100MiB，
// 文件 > 30GB 时用 512MiB（网盘对分片数量有上限）。
// 自定义分片大小优先（配置项 custom_upload_part_size，MB）。
//
// 注意：曾自行编造 1MiB/2MiB/... 的阶梯表，导致小文件被切成多片 1MiB 分片，
// 移动云 create 直接返回 04000002「请求参数不合法」。
func (d *Yun139Driver) partSizeFor(size int64) int64 {
	if d.customPartSize > 0 {
		return d.customPartSize
	}
	if size > 30*1024*1024*1024 {
		return 512 * 1024 * 1024
	}
	return 100 * 1024 * 1024
}

// buildPartInfos 按分片大小生成 partInfos（含 ParallelHashCtx.PartOffset）
func buildPartInfos(size, partSize int64) []PartInfo {
	partCount := int64(1)
	if size > partSize {
		partCount = (size + partSize - 1) / partSize
	}
	parts := make([]PartInfo, 0, partCount)
	for i := int64(0); i < partCount; i++ {
		start := i * partSize
		byteSize := partSize
		if size-start < byteSize {
			byteSize = size - start
		}
		parts = append(parts, PartInfo{
			PartNumber: int(i + 1),
			PartSize:   byteSize,
			ParallelHashCtx: ParallelHashCtx{
				PartOffset: start,
			},
		})
	}
	return parts
}

// computeSHA256 整文件 SHA256（移动云 create 需要 contentHash + contentHashAlgorithm）
func computeSHA256(file *os.File) (string, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", fmt.Errorf("seek file failed: %w", err)
	}
	h := sha256.New()
	if _, err := io.Copy(h, file); err != nil {
		return "", fmt.Errorf("calculate sha256 failed: %w", err)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// createUpload 创建上传任务，返回 fileId/uploadId 与首批分片直传地址
func (d *Yun139Driver) createUpload(ctx context.Context, parentFileID, name string,
	contentHash string, size int64, parts []PartInfo) (*PersonalUploadResp, error) {

	// 首批最多 100 片（服务端单次返回上限）
	firstParts := parts
	if len(firstParts) > partURLBatchSize {
		firstParts = firstParts[:partURLBatchSize]
	}

	var resp PersonalUploadResp
	err := d.post(ctx, endpointCreate, map[string]any{
		"contentHash":          contentHash,
		"contentHashAlgorithm": contentHashAlgorithm,
		"contentType":          "application/octet-stream",
		"parallelUpload":       false,
		"partInfos":            firstParts,
		"size":                 size,
		"parentFileId":         parentFileID,
		"name":                 name,
		"type":                 "file",
		"fileRenameMode":       uploadFileNameModeAutoRename,
	}, &resp)
	if err != nil {
		return nil, err
	}
	return &resp, nil
}

// getMorePartURLs 补取后续分片的直传地址（每批最多 100 片）
func (d *Yun139Driver) getMorePartURLs(ctx context.Context, fileID, uploadID string,
	parts []PartInfo, account string) ([]PersonalPartInfo, error) {

	var all []PersonalPartInfo
	for i := 0; i < len(parts); i += partURLBatchSize {
		end := i + partURLBatchSize
		if end > len(parts) {
			end = len(parts)
		}
		batch := parts[i:end]

		var resp PersonalUploadURLResp
		err := d.post(ctx, endpointGetUploadUrl, map[string]any{
			"fileId":    fileID,
			"uploadId":  uploadID,
			"partInfos": batch,
			"commonAccountInfo": map[string]any{
				"account":     account,
				"accountType": 1,
			},
		}, &resp)
		if err != nil {
			return nil, err
		}
		all = append(all, resp.Data.PartInfos...)
	}
	return all, nil
}

// uploadPart PUT 单个分片到直传地址
func (d *Yun139Driver) uploadPart(ctx context.Context, uploadURL string, file *os.File,
	offset, size int64) error {

	reader := io.NewSectionReader(file, offset, size)
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, uploadURL, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("Content-Length", strconv.FormatInt(size, 10))
	req.Header.Set("Origin", "https://yun.139.com")
	req.Header.Set("Referer", "https://yun.139.com/")
	req.ContentLength = size

	resp, err := d.client.Do(req)
	if err != nil {
		return fmt.Errorf("upload part failed: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("upload part status: %d, body: %s", resp.StatusCode, truncateBody(string(body), 256))
	}
	return nil
}

// uploadPartInfos 并发上传给定分片（分片号需与 partInfos 对应）
func (d *Yun139Driver) uploadPartInfos(ctx context.Context, uploadInfos []PersonalPartInfo,
	file *os.File, allParts []PartInfo) error {

	if len(uploadInfos) == 0 {
		return nil
	}
	// 按 partNumber 升序，便于与 allParts 对齐
	sorted := make([]PersonalPartInfo, len(uploadInfos))
	copy(sorted, uploadInfos)
	sort.Slice(sorted, func(i, j int) bool {
		return sorted[i].PartNumber < sorted[j].PartNumber
	})

	threads := d.uploadThread
	if threads > len(sorted) {
		threads = len(sorted)
	}

	sem := make(chan struct{}, threads)
	var wg sync.WaitGroup
	errChan := make(chan error, len(sorted))

	for _, info := range sorted {
		index := info.PartNumber - 1
		if index < 0 || index >= len(allParts) {
			return fmt.Errorf("invalid partNumber %d: out of range (total %d)",
				info.PartNumber, len(allParts))
		}
		part := allParts[index]

		wg.Add(1)
		go func(info PersonalPartInfo, part PartInfo) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if err := d.uploadPart(ctx, info.UploadURL, file,
				part.ParallelHashCtx.PartOffset, part.PartSize); err != nil {
				errChan <- fmt.Errorf("upload part %d failed: %w", info.PartNumber, err)
				return
			}
			logx.C(ctx).Debugf("yun139 uploaded part %d", info.PartNumber)
		}(info, part)
	}

	wg.Wait()
	close(errChan)

	for err := range errChan {
		return err
	}
	return nil
}

// completeUpload 合并分片完成上传
func (d *Yun139Driver) completeUpload(ctx context.Context, fileID, uploadID, contentHash string) error {
	return d.post(ctx, endpointComplete, map[string]any{
		"contentHash":          contentHash,
		"contentHashAlgorithm": contentHashAlgorithm,
		"fileId":               fileID,
		"uploadId":             uploadID,
	}, nil)
}
