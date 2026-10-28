# pfm-plugin-driver-yun139

移动云盘存储驱动，pfm 的官方插件（独立进程）。

## 这是什么

pfm 核心只内置 `local`；其余网盘以**独立进程插件**提供，通过 loopback RPC 与宿主通信
（协议定义在 pfm 仓库的 `proto/wsp/plugin/driver.proto`，实现参考 `plugin/sdk`）。

⚠️ 插件与宿主**同权限**运行：能读宿主的 `config.yaml`（含全部 token）与 `data/`。
只安装官方发布或自己构建的二进制。

## 构建

```bash
# 需要 pfm 源码在同一父目录（go.mod 里用 replace 指向 ../pfm）
go build -o pfm-plugin-driver-yun139 .
```

## 安装

```
plugins/pfm-plugin-driver-yun139/
  plugin.json
  pfm-plugin-driver-yun139
```

配置里打开 `plugin.enabled: true`，或从官方索引安装：`pfm plugin install pfm-plugin-driver-yun139`。

## 发布

```bash
scripts/make-release.sh --version 1.0.0 --seq 1 \
  --url-prefix https://<发布地址>/ --key <索引签名私钥>
```

## 许可

与 pfm 主仓库一致（AGPL-3.0）。分发二进制时须同时提供对应源码。
