package yun139

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/robfig/cron/v3"
	"jenken827.com/jenken827/pfm/driver/types"
	"jenken827.com/jenken827/pfm/pkg/llog"
	"jenken827.com/jenken827/pfm/proto/gen/entity"
	"jenken827.com/jenken827/pfm/proto/gen/native"
	"jenken827.com/jenken827/pfm/utils"
)

// refreshCronSpec Authorization 巡检周期（12 小时，与 OpenList 一致）。
// 巡检只在剩余有效期不足 refreshThreshold 时才真正刷新，不无条件轮换 token。
const refreshCronSpec = "0 0 */12 * * *"

// int32Ptr 返回 int32 指针（ConfigField.MultilineRows 为 *int32）
func int32Ptr(v int32) *int32 {
	return &v
}

func init() {
	metadata := &native.DriverInfo{
		DriverId: utils.StringPtr(types.DriverYun139),
		Capabilities: []native.DriverCapability{
			native.DriverCapability_DRIVER_CAPABILITY_BATCH_DELETE,
			native.DriverCapability_DRIVER_CAPABILITY_DIRECT_LINK,
			native.DriverCapability_DRIVER_CAPABILITY_REMOTE_LIST,
		},
		Name:        utils.StringPtr("YUN139"),
		DisplayName: utils.StringPtr("移动云盘"),
		Description: utils.StringPtr("移动云盘（139云盘）新版个人云存储提供者"),
		IconName:    utils.StringPtr("cloud"),
		ConfigFields: []*native.ConfigField{
			{
				Name:          utils.StringPtr("authorization"),
				FieldType:     native.ConfigFieldType_STRING.Enum(),
				Label:         utils.StringPtr("Authorization"),
				Placeholder:   utils.StringPtr("从 yun.139.com 复制的 Authorization 头值"),
				HelperText:    utils.StringPtr("浏览器登录 yun.139.com → F12 → 网络 → 任一请求 → 复制 Authorization 头的值（去掉 Basic 前缀）。驱动会在剩余有效期不足 15 天时自动续期并回写，无需账号密码"),
				Required:      utils.BoolPtr(true),
				IconName:      utils.StringPtr("vpn_key"),
				InputType:     utils.StringPtr("password"),
				MultilineRows: int32Ptr(3),
			},
			{
				Name:         utils.StringPtr("root_id"),
				FieldType:    native.ConfigFieldType_STRING.Enum(),
				Label:        utils.StringPtr("根目录 FileId"),
				Placeholder:  utils.StringPtr("/"),
				HelperText:   utils.StringPtr("新版个人云根目录为 /，一般无需修改"),
				Required:     utils.BoolPtr(false),
				DefaultValue: utils.StringPtr("/"),
				IconName:     utils.StringPtr("folder_open"),
			},
			{
				Name:         utils.StringPtr("custom_upload_part_size"),
				FieldType:    native.ConfigFieldType_NUMBER.Enum(),
				Label:        utils.StringPtr("自定义分片大小(MB)"),
				Placeholder:  utils.StringPtr("0"),
				HelperText:   utils.StringPtr("0 为自动（按文件大小选择 1-8MB）"),
				Required:     utils.BoolPtr(false),
				DefaultValue: utils.StringPtr("0"),
				IconName:     utils.StringPtr("storage"),
				InputType:    utils.StringPtr("number"),
			},
			{
				Name:         utils.StringPtr("upload_thread"),
				FieldType:    native.ConfigFieldType_STRING.Enum(),
				Label:        utils.StringPtr("上传并发分片数"),
				Placeholder:  utils.StringPtr("3"),
				HelperText:   utils.StringPtr("并发上传的分片数（1-32）"),
				Required:     utils.BoolPtr(false),
				DefaultValue: utils.StringPtr("3"),
				IconName:     utils.StringPtr("speed"),
				InputType:    utils.StringPtr("number"),
			},
		},
	}

	types.RegisterStorageDriverWithMetadata(newDriver, metadata)
}

// newDriver 构造移动云盘驱动实例
func newDriver(provider *entity.StorageProviderORM) (types.StorageDriver, error) {
	cfg := &native.Yun139DriverConfig{}
	if provider.Config != nil && *provider.Config != "" {
		if err := json.Unmarshal([]byte(*provider.Config), cfg); err != nil {
			llog.L().Errorf("yun139 unmarshal config failed: %v", err)
			return nil, err
		}
	}

	authorization := cfg.GetAuthorization()
	if authorization == "" {
		// 缺少凭据不阻断初始化（与其它云盘驱动一致），实际请求时报错
		llog.L().Warnf("yun139 authorization is empty for provider %d: %s",
			providerID(provider), errMissingAuthorization.Error())
	}

	d := &Yun139Driver{
		Config:         cfg,
		Orm:            provider,
		ProviderConfig: types.ProviderConfigFromORM(provider),
		refresher: &tokenRefresher{
			authorization: authorization,
		},
		cloudHost:      personalCloudHost,
		uploadThread:   parseUploadThread(cfg.GetUploadThread()),
		customPartSize: cfg.GetCustomUploadPartSize() * 1024 * 1024, // MB → bytes
		client:         newHTTPClient(),
	}

	// 初始化即校验 Authorization（必要时自动续期并持久化）
	if err := d.warmup(); err != nil {
		llog.L().Warnf("yun139 warmup failed for provider %d: %v",
			providerID(provider), err)
	}

	// 启动定时刷新（provider 生命周期内有效，Close 时停止）
	d.startRefreshCron()

	return d, nil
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
	llog.L().Infof("yun139 ready, host: %s, account: %s", d.cloudHost, d.account())
	return nil
}

// startRefreshCron 启动 Authorization 定时巡检（临近过期才刷新）
func (d *Yun139Driver) startRefreshCron() {
	c := cron.New(cron.WithSeconds())
	if _, err := c.AddFunc(refreshCronSpec, d.cronRefresh); err != nil {
		llog.L().Errorf("yun139 add refresh cron failed: %v", err)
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
		llog.L().Warnf("yun139 cron refresh authorization failed: %v", err)
		return
	}
	if renewed {
		llog.L().Infof("yun139 cron refreshed authorization")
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

// providerID 安全读取 provider id（日志用）
func providerID(provider *entity.StorageProviderORM) uint32 {
	if provider == nil || provider.Id == nil {
		return 0
	}
	return *provider.Id
}
