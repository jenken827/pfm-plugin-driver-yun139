# pfm-plugin-driver-yun139

移动云盘（139 云盘，新版个人云）存储驱动，[pfm](https://github.com/jenken827/pfm) 的官方插件（独立进程）。

部分方法的实现参考了 [OpenList](https://github.com/OpenListTeam/OpenList) 的 `drivers/139`。

## 这是什么

[pfm](https://github.com/jenken827/pfm) 核心只内置 `local`；其余网盘以**独立进程插件**提供，通过 loopback RPC 与宿主通信
（协议定义在 [pfm-plugin-sdk](https://github.com/jenken827/pfm-plugin-sdk) 的 `proto/plugin` 与 `proto/abi`）。

⚠️ 插件与宿主**同权限**运行：能读宿主的 `config.yaml`（含全部 token）与 `data/`。
只安装官方发布或自己构建的二进制。

驱动只实现移动云盘**新版个人云**（`personal_new`）：API 主机由路由策略动态查询（不硬编码），
请求带 `mcloud-sign` 签名。家庭云 / 群组云 / 分享挂载走的是另外几套接口，未实现。

日志走 stderr，由宿主逐行转发进宿主日志（`[plugin yun139 stderr] ...`）；级别可用环境变量
`PFM_PLUGIN_LOG_LEVEL`（`debug` / `info` / `warn` / `error`，默认 `info`）调整。

## 授权（浏览器里复制 Authorization）

移动云盘个人云没有可对外开放的应用授权，驱动用的是**网页登录态**：

1. 浏览器登录 <https://yun.139.com>；
2. F12 → 网络 → 任选一个请求 → 复制 `Authorization` 头的值（**去掉 `Basic ` 前缀**）；
3. 粘贴到配置的 `Authorization` 字段。

这串值是 `base64("encryptKey:account:token|…|过期毫秒时间戳")`，驱动会解析出账号与过期时间：

- 剩余有效期 **≤ 15 天**时，自动调用移动云官方续期接口
  `https://aas.caiyun.feixin.10086.cn/tellin/authTokenRefresh.do`（XML 协议，不需要账号密码）刷新，
  并把轮换后的 `Authorization` **自动回写**到 provider 配置；
- 每 **12 小时**巡检一次，只有临近过期才真正刷新，不会无条件轮换令牌；
- 定时任务随 provider 生命周期结束（`Close`）停止；
- 令牌彻底失效（服务端拒绝续期）时会报「请重新从 yun.139.com 复制 Authorization」。

使用最小配置：

| 字段 | 值 |
|---|---|
| Authorization | 从 yun.139.com 复制的头值（不含 `Basic `） |
| 根目录 FileId | 保持默认 `/` |
| 自定义分片大小 / 上传并发 | 保持默认 `0` / `3` |

> 这串 Authorization 等同账号登录态，能读写整个网盘；不要贴到公开渠道，也不要提交进仓库。

## 配置项

| 字段 | 说明 | 默认 |
|---|---|---|
| `authorization` | 浏览器复制的 Authorization 头值（必填） | 空 |
| `root_id` | 根目录 fileId | `/` |
| `custom_upload_part_size` | 自定义分片大小（MB）；`0` = 自动（默认 100MB，>30GB 用 512MB） | `0` |
| `upload_thread` | 并发上传分片数（1-32） | `3` |

配置结构由本仓库自己定义（`driver/yun139/config.go`），表单字段在 `init.go` 声明；宿主只把
`storage_providers.config` 当作不透明 JSON 字符串存取。JSON 键名与 `ConfigField.Name` 逐字一致，
加/改一个配置项只需要改本仓库，不用动宿主或 proto。

## 能力

- **上传**：分片直传（`create` 拿直传地址 → 批量 `getUploadUrl` 补地址 → 并发 PUT → `complete`），
  同名自动重命名；建目录用 `force_rename`（移动云对目录不接受 `auto_rename`）。
- **目录**：物理目录按年/月/数字子目录自动分配创建，路径逐级解析为 fileId 并缓存。
- **下载**：直链（`DirectLink`）+ HTTP Range 分片读取；服务端忽略 Range 时手动丢弃前置字节。
- **加密**：与 pfm 的内容加密互通，上传前加密、下载时解密。
- **删除**：按 fileId 逐个移入回收站。
- **只读列举**：支持 `RemoteLister`，可用于对账与孤儿文件清理。
- **令牌巡检**：12 小时一次的 Authorization 巡检（临近过期才刷新），随 `Close` 停止。

## 与 OpenList 的对应关系

`drivers/139` 是新版个人云实现的参考，下面这些部分按其行为与参数重写（代码仍按 pfm 的驱动接口组织）：

| 部分 | 参考内容 |
|---|---|
| 端点、`mcloud-sign` 签名（md5 + 排序参数）、个人云主机动态查询 | `drivers/139/util.go`、`driver.go` |
| Authorization 解析（base64 三段 + 过期时间）、15 天阈值与续期接口 | `drivers/139/util.go`、`driver.go` |
| 上传编排：分片大小（100MB / >30GB 用 512MB）、`partInfos`、批量 `getUploadUrl`、`complete` | `drivers/139/driver.go`、`upload.go` |
| 目录创建 `force_rename`、上传 `auto_rename` | `drivers/139/driver.go` |
| 删除走回收站、直链获取 | `drivers/139/driver.go`、`util.go` |

OpenList 与 pfm 同为 AGPL-3.0。

## 构建

本插件**不 import 宿主仓库的任何代码**，只依赖插件 SDK
（`github.com/jenken827/pfm-plugin-sdk`）；SDK 版本写在 `go.mod` 里，按 tag 从 Go module 代理取：

```bash
go build -trimpath -o pfm-plugin-driver-yun139 .
```

要同时改 SDK 时用工作区把两个目录并起来，`go.work` 不入库：

```bash
go work init . ../pfm-plugin-sdk
```

插件与 SDK 的协议版本必须一致：SDK 的 `plugin/sdk.AbiVersion` 变了就要重编插件，
宿主加载时也会比对，不一致会直接报「协议版本 N 与宿主 M 不兼容」。

## 安装

目录布局（放到 [pfm](https://github.com/jenken827/pfm) 的 `plugin.dir` 下）：

```
plugins/pfm-plugin-driver-yun139/
  plugin.json
  pfm-plugin-driver-yun139
```

然后打开配置：

```yaml
plugin:
  enabled: true
```

发布进官方索引后可用 `pfm plugin install pfm-plugin-driver-yun139` 安装。

## 发布

推送 tag 即自动构建并发布（`.github/workflows/release.yml`）：

```bash
# 1) 先把 plugin.json 的 version 改成要发的版本
# 2) 打 tag 并推送（tag 必须等于 v<version>，否则工作流直接失败）
git tag v1.0.0
git push origin v1.0.0
```

工作流交叉编译 `linux-amd64` / `linux-arm64` / `darwin-amd64` / `darwin-arm64` /
`windows-amd64`，把 `pfm-plugin-driver-yun139-<version>-<platform>.tar.gz`、`checksums.txt`
与 `index-entries.json` 作为资产发布到该 tag 的 GitHub Release。Release 说明由提交历史生成：
`上一个 tag..本 tag` 范围内的提交标题（首个版本列全部提交）。失败可重跑（同名资产覆盖、
说明重写、Release 重新标为已发布，不会重复建）。

发布后把 `index-entries.json` 里的条目并进 `pfm-plugins-index` 的 `index.json`（`seq` 递增），
在索引仓库重新签名——整份索引共用一个单调递增的 `seq`，所以签名不在本仓库的 CI 里做。

分支与 PR 的常规检查（编译 / vet / gofmt / 测试 / `plugin.json` 字段校验）在
`.github/workflows/ci.yml`。

### 没有 CI 时的手工发布

```bash
# 当前平台打包 + 生成签名索引（私钥只在发布机上使用，不入仓库）
scripts/make-release.sh --version 1.0.0 --seq 1 \
  --repo <owner>/pfm-plugin-driver-yun139 \
  --base-url <包所在地址> --key <索引签名私钥>

# 或只为多平台包生成索引条目
scripts/package.sh --version 1.0.0 --goos linux --goarch arm64 --out dist
scripts/make-index-entries.sh --version 1.0.0 --tag v1.0.0 \
  --repo <owner>/pfm-plugin-driver-yun139 --dir dist
```

包名、可执行文件名、`kind` / `driver_id` 这些字段都从 `plugin.json` 取，脚本里没有第二处定义。

## 许可

与 [pfm 主仓库](https://github.com/jenken827/pfm) 一致（AGPL-3.0），部分实现参考
[OpenList](https://github.com/OpenListTeam/OpenList)（AGPL-3.0）。分发二进制时须同时提供对应源码。
