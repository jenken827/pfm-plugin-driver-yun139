package yun139

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/jenken827/pfm-plugin-sdk/driver/types"
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk"
	"github.com/jenken827/pfm-plugin-sdk/plugin/sdk/logx"
	"github.com/jenken827/pfm-plugin-sdk/proto/gen/abi"
	"github.com/robfig/cron/v3"
)

// DriverID 是本驱动的身份（落库在 storage_providers.provider_type）。
//
// 驱动身份由驱动自己声明：SDK 不认识任何具体驱动。发布后不可更改。
const DriverID = "yun139"

// refreshCronSpec Authorization 巡检周期（12 小时，与 OpenList 一致）。
// 巡检只在剩余有效期不足 refreshThreshold 时才真正刷新，不无条件轮换 token。
const refreshCronSpec = "0 0 */12 * * *"

// int32Ptr 返回 int32 指针（ConfigField.MultilineRows 为 *int32）
func int32Ptr(v int32) *int32 {
	return &v
}

func init() {
	metadata := &abi.DriverInfo{
		DriverId: sdk.StringPtr(DriverID),
		Capabilities: []abi.DriverCapability{
			abi.DriverCapability_DRIVER_CAPABILITY_BATCH_DELETE,
			abi.DriverCapability_DRIVER_CAPABILITY_DIRECT_LINK,
			abi.DriverCapability_DRIVER_CAPABILITY_REMOTE_LIST,
		},
		Name:        sdk.StringPtr("YUN139"),
		DisplayName: sdk.StringPtr("移动云盘"),
		Description: sdk.StringPtr("移动云盘（139云盘）新版个人云存储提供者"),
		IconName:    sdk.StringPtr("cloud"),
		ConfigFields: []*abi.ConfigField{
			{
				Name:          sdk.StringPtr("authorization"),
				FieldType:     abi.ConfigFieldType_STRING.Enum(),
				Label:         sdk.StringPtr("Authorization"),
				Placeholder:   sdk.StringPtr("从 yun.139.com 复制的 Authorization 头值"),
				HelperText:    sdk.StringPtr("浏览器登录 yun.139.com → F12 → 网络 → 任一请求 → 复制 Authorization 头的值（去掉 Basic 前缀）。驱动会在剩余有效期不足 15 天时自动续期并回写，无需账号密码"),
				Required:      sdk.BoolPtr(true),
				IconName:      sdk.StringPtr("vpn_key"),
				InputType:     sdk.StringPtr("password"),
				MultilineRows: int32Ptr(3),
			},
			{
				Name:         sdk.StringPtr("root_id"),
				FieldType:    abi.ConfigFieldType_STRING.Enum(),
				Label:        sdk.StringPtr("根目录 FileId"),
				Placeholder:  sdk.StringPtr("/"),
				HelperText:   sdk.StringPtr("新版个人云根目录为 /，一般无需修改"),
				Required:     sdk.BoolPtr(false),
				DefaultValue: sdk.StringPtr("/"),
				IconName:     sdk.StringPtr("folder_open"),
			},
			{
				Name:         sdk.StringPtr("custom_upload_part_size"),
				FieldType:    abi.ConfigFieldType_NUMBER.Enum(),
				Label:        sdk.StringPtr("自定义分片大小(MB)"),
				Placeholder:  sdk.StringPtr("0"),
				HelperText:   sdk.StringPtr("0 为自动（默认 100MB，>30GB 用 512MB）；单位 MB"),
				Required:     sdk.BoolPtr(false),
				DefaultValue: sdk.StringPtr("0"),
				IconName:     sdk.StringPtr("storage"),
				InputType:    sdk.StringPtr("number"),
			},
			{
				Name:         sdk.StringPtr("upload_thread"),
				FieldType:    abi.ConfigFieldType_NUMBER.Enum(),
				Label:        sdk.StringPtr("上传并发分片数"),
				Placeholder:  sdk.StringPtr("3"),
				HelperText:   sdk.StringPtr("并发上传的分片数（1-32）"),
				Required:     sdk.BoolPtr(false),
				DefaultValue: sdk.StringPtr("3"),
				IconName:     sdk.StringPtr("speed"),
				InputType:    sdk.StringPtr("number"),
			},
		},
	}

	types.RegisterStorageDriverWithMetadata(func(provider *types.Provider) (types.StorageDriver, error) {
		cfg := &Config{}
		if provider.ConfigJSON != "" {
			if err := json.Unmarshal([]byte(provider.ConfigJSON), cfg); err != nil {
				logx.L().Errorf("yun139 unmarshal config failed: %v", err)
				return nil, err
			}
		}

		if cfg.Authorization == "" {
			// 缺少凭据不阻断初始化（与其它云盘驱动一致），实际请求时报错
			logx.L().Warnf("yun139 authorization is empty for provider %d: %s",
				provider.ID, errMissingAuthorization.Error())
		}

		d := &Yun139Driver{
			Config:         cfg,
			providerID:     provider.ID,
			ProviderConfig: provider.Config,
			refresher: &tokenRefresher{
				authorization: cfg.Authorization,
			},
			cloudHost:      personalCloudHost,
			uploadThread:   parseUploadThread(cfg.UploadThread.String()),
			customPartSize: cfg.CustomUploadPartSize.Int() * 1024 * 1024, // MB → bytes
			client:         newHTTPClient(),
		}

		// 初始化即校验 Authorization（必要时自动续期并持久化）
		if err := d.warmup(); err != nil {
			logx.L().Warnf("yun139 warmup failed for provider %d: %v",
				provider.ID, err)
		}

		// 启动定时刷新（provider 生命周期内有效，Close 时停止）
		d.startRefreshCron()

		return d, nil
	}, metadata)
}

// warmup 校验 Authorization 并解析账号
func (d *Yun139Driver) warmup() error {
	ctx := context.Background()
	if err := d.ensureAuthorization(ctx); err != nil {
		return err
	}

	// 个人云 API 主机必须动态查询（不能硬编码，见 personalCloudHost 注释）
	if err := d.resolveCloudHost(ctx); err != nil {
		return err
	}

	// 列一次根目录，确认凭据可用并缓存账号
	if _, err := d.listFiles(ctx, d.rootID()); err != nil {
		return fmt.Errorf("verify authorization by listing root failed: %w", err)
	}
	logx.L().Infof("yun139 ready, host: %s, account: %s", d.cloudHost, d.account())
	return nil
}

// startRefreshCron 启动 Authorization 定时巡检（临近过期才刷新）
func (d *Yun139Driver) startRefreshCron() {
	c := cron.New(cron.WithSeconds())
	if _, err := c.AddFunc(refreshCronSpec, d.cronRefresh); err != nil {
		logx.L().Errorf("yun139 add refresh cron failed: %v", err)
		return
	}
	c.Start()
	d.cron = c
}

// cronRefresh 定时巡检：剩余有效期不足时才刷新（不再无条件轮换）
func (d *Yun139Driver) cronRefresh() {
	ctx := context.Background()
	renewed, err := d.refresher.refreshPeriodically(ctx, d.persistAuthorization)
	if err != nil {
		logx.L().Warnf("yun139 cron refresh authorization failed: %v", err)
		return
	}
	if renewed {
		logx.L().Infof("yun139 cron refreshed authorization")
	}
}

// parseUploadThread 解析上传并发数（1-32，默认 3）
func parseUploadThread(s string) int {
	if s == "" {
		return 3
	}
	t, err := strconv.Atoi(s)
	if err != nil || t < 1 || t > 32 {
		return 3
	}
	return t
}
