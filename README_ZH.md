<p align="center">
  <a href="https://silo.pgsty.com/zh/">
    <img src=".github/silo-logo.svg" alt="Silo" width="160">
  </a>
</p>

<h1 align="center">mcli</h1>

<p align="center">
  <strong>Silo 命令行客户端 —— 由 PIGSTY 维护的 MinIO 兼容客户端分支</strong>
</p>

<p align="center">
  <a href="https://silo.pgsty.com/zh/">官网</a> ·
  <a href="https://silo.pgsty.com/zh/reference/minio-mc/">文档</a> ·
  <a href="https://silo.pgsty.com/zh/download/#client">下载</a> ·
  <a href="https://silo.pgsty.com/zh/tags/mcli/">版本说明</a> ·
  <a href="https://silo.pgsty.com/zh/compatibility/mcli/">兼容性</a> ·
  <a href="https://silo.pgsty.com/zh/about/security/">安全策略</a> ·
  <a href="README.md">English</a>
</p>

<p align="center">
  <a href="https://silo.pgsty.com/zh/"><img alt="中文官网" src="https://img.shields.io/badge/%E5%AE%98%E7%BD%91-silo.pgsty.com%2Fzh-1d588c"></a>
  <a href="https://github.com/pgsty/mc/releases"><img alt="GitHub Release" src="https://img.shields.io/github/v/release/pgsty/mc?include_prereleases&label=release&logo=github"></a>
  <a href="https://hub.docker.com/r/pgsty/mc"><img alt="Docker Pulls" src="https://img.shields.io/docker/pulls/pgsty/mc?logo=docker"></a>
  <a href="go.mod"><img alt="Go Version" src="https://img.shields.io/github/go-mod/go-version/pgsty/mc?logo=go"></a>
  <a href="LICENSE"><img alt="License" src="https://img.shields.io/badge/license-AGPLv3-blue"></a>
</p>

> [!IMPORTANT]
> `pgsty/mc` 是由 [Pigsty](https://pigsty.cc) 独立维护、从开源 [MinIO Client](https://github.com/minio/mc) 延续而来的社区分支。本项目与 MinIO, Inc. 不存在隶属、背书或赞助关系；文中使用 “MinIO” 仅用于说明上游项目及兼容谱系。

## 最新版本

**[mcli 20261226](https://github.com/pgsty/mc/releases/tag/RELEASE.2026-12-26T00-00-00Z)** 的软件包版本为 `20261226000000.0.0`。独立客户端复制对象时会同时保留同名 HTTP 头和用户元数据。跨别名复制请使用 `mcli cp -a`，并[单独核对对象标签](https://silo.pgsty.com/zh/release/mc/20261226/#metadata)。标准 SILO Server 镜像和 Helm 7.3.6 仍使用 mcli 20261216。

[更新日志](CHANGELOG.md) · [发布说明](https://silo.pgsty.com/zh/release/mc/20261226/)

切换任一站点前，暂停两端的 `mcli mirror` 任务。升级后按[核对清单](https://silo.pgsty.com/zh/release/mc/20261226/#upgrade)重新盘点源端与目标端，再恢复同步。

## 概述

`pgsty/mc` 维护一条基于上游 MinIO Client 最后一个提交 [`77f82e18`](https://github.com/minio/mc/commit/77f82e18b5401a65958f1619df6ebb994634bd88) 的下游版本线。在上游仓库归档后，本分支让客户端与 [Silo](https://silo.pgsty.com/zh/) 对象存储服务器共用同一条受维护的供应链完成构建、修补、测试和发布，同时仍是面向文件系统与 Amazon S3 兼容对象存储的通用客户端。

本分支遵循一条原则：**改名的是发行产物与分发渠道，不是你使用的工具。** 独立归档包与 Linux 软件包以 `mcli` 命名，并保留熟悉的命令语法、配置与协议接口；正确性与安全修复引入的行为差异另行说明。完整的差异清单随版本更新，见[兼容性说明](https://silo.pgsty.com/zh/compatibility/mcli/)。

项目统一门户为 [silo.pgsty.com](https://silo.pgsty.com/zh/)，集中提供命令参考、下载安装、版本与安全动态，以及项目法律信息。

## 按需求选择入口

| 需求 | 权威入口 |
| :-- | :-- |
| 项目概览与全站导航 | [Silo 官网](https://silo.pgsty.com/zh/) |
| `mcli` 安装方式与软件下载 | [下载与安装](https://silo.pgsty.com/zh/download/#client) |
| 客户端与管理命令参考 | [`mcli` 命令参考](https://silo.pgsty.com/zh/reference/minio-mc/) · [`mcli admin` 命令参考](https://silo.pgsty.com/zh/reference/minio-mc-admin/) |
| 本客户端的版本说明 | [`mcli` 版本说明](https://silo.pgsty.com/zh/tags/mcli/) |
| 与上游 `mc` 的差异 | [`mcli` 兼容性说明](https://silo.pgsty.com/zh/compatibility/mcli/) |
| 项目动态与安全通告 | [博客](https://silo.pgsty.com/zh/blog/) · [版本发布](https://silo.pgsty.com/zh/blog/release/)与[安全通告](https://silo.pgsty.com/zh/blog/security/) |
| 带版本的归档包、软件包、校验和与源码 | [GitHub Releases](https://github.com/pgsty/mc/releases) |
| 缺陷报告与功能讨论 | [GitHub Issues](https://github.com/pgsty/mc/issues) |
| 私密漏洞报告 | [安全策略](https://silo.pgsty.com/zh/about/security/) |
| 许可证、署名与商标信息 | [`LICENSE`](LICENSE) · [`NOTICE`](NOTICE) · [`CREDITS`](CREDITS) · 门户的[许可证](https://silo.pgsty.com/zh/about/license/)、[署名归属](https://silo.pgsty.com/zh/about/attribution/)与[商标政策](https://silo.pgsty.com/zh/about/trademark/)页面 |

## 相关项目

| 仓库 | 说明 |
| :-- | :-- |
| [`pgsty/silo`](https://github.com/pgsty/silo) | Silo 对象存储服务器 —— 本客户端配套的 S3 兼容 MinIO fork |
| [`pgsty/mc`](https://github.com/pgsty/mc) | 本仓库 —— Silo 客户端，以 `mcli` 发行、保留 `mc` 命令名 |
| [`pgsty/silo-console`](https://github.com/pgsty/silo-console) | Silo 服务器的 Web 管理控制台 |
| [`pgsty/silo-pkg`](https://github.com/pgsty/silo-pkg) | 为 Silo 系 fork 维护的共享 Go 包 |
| [`pgsty/pigsty`](https://github.com/pgsty/pigsty) | Pigsty —— 内置 Silo 作为对象存储的 PostgreSQL 发行版 |

## 维护政策

活跃的 `main` 版本线覆盖：

- 构建、工具链与依赖项维护；
- 适用的安全修复与敏感输出加固；
- 针对可复现缺陷与 Silo 互操作问题的范围明确的修复；
- 带版本的归档包、Linux 软件包、校验和与多架构镜像；
- 发布自动化、文档与 Pigsty 集成。

改动保持克制，并在可行时提供测试。所有维护均为尽力而为，不承诺固定的响应、修复或发布时间。

### 范围之外

- 独立客户端路线图、新对象存储协议或假设性的新命令；
- 大规模重写或显著扩大下游差异的改动；
- 历史版本或多条支持分支；
- 商业支持、SLA、7×24 服务或 SUBNET 服务；
- 对所有 S3 实现或 MinIO 未来私有 API 的兼容保证。

## 治理

客户端与 [Silo 服务端](https://github.com/pgsty/silo) 共同维护。提交要求 DCO 签署并经过 CI 验证；允许直接推送 main，制品发布另行要求精确标签提交的工作流通过。`RELEASE.YYYY-MM-DDTHH-MM-SSZ` 标签由管理员创建且不可变。发布与安全说明见[项目门户](https://silo.pgsty.com/zh/blog/release/)，上游版权及第三方声明保留。

## 兼容策略

本分支尽量保留：

- `github.com/minio/mc` module path、`~/.mc` 配置与用户熟悉的命令行为；
- S3 Signature V2/V4 访问方式，以及常用 MinIO/Silo 管理流程；
- `RELEASE.YYYY-MM-DDTHH-MM-SSZ` 标签与容器的 `mc` 入口；
- 源码构建使用 `mc`，独立归档包与 Linux 软件包使用 `mcli`；Silo 镜像同时提供两个命令名。

所有连往 MinIO 运营服务的通道 —— 更新源、SUBNET、遥测与预置的 `play` 别名 —— 均已切断；受影响的命令为脚本兼容而保留，并以稳定错误退出。其中 `mc update` 已被有意禁用：请通过 [Pigsty 软件仓库](https://pigsty.cc/docs/repo/infra/list/#object-storage) 或 [GitHub Releases](https://github.com/pgsty/mc/releases) 升级。

兼容是目标，而非保证。服务端专用管理命令可能随版本变化。请锁定版本、阅读[版本说明](https://silo.pgsty.com/zh/tags/mcli/)与[兼容性说明](https://silo.pgsty.com/zh/compatibility/mcli/)、保留回滚路径，并在生产使用前针对目标服务完成测试。

## 下载与发行产物

请先在[下载与安装](https://silo.pgsty.com/zh/download/#client)页面选择合适的客户端安装方式；GitHub Releases 仍是带版本归档包、软件包、校验和与源码归档的获取位置。

| 产物 | 位置 |
| :-- | :-- |
| 源码 | [`github.com/pgsty/mc`](https://github.com/pgsty/mc) |
| 独立归档包 | [GitHub Releases](https://github.com/pgsty/mc/releases)，提供 Linux、macOS、Windows 的 `amd64` 与 `arm64` 版本，命令名为 `mcli` |
| Linux 软件包 | 面向 `x86_64`/`aarch64` 的 RPM、DEB 与 APK，同时通过 [Pigsty 软件仓库](https://pigsty.cc/docs/repo/infra/list/#object-storage) 分发 |
| 容器镜像 | [`pgsty/mc`](https://hub.docker.com/r/pgsty/mc)，支持 `linux/amd64` 与 `linux/arm64` 多架构清单，以 `mc` 作为入口 |
| Silo 内置客户端 | [`pgsty/silo`](https://hub.docker.com/r/pgsty/silo) 以 `mcli` 提供本客户端，并保留 `mc` 兼容别名 |

### Go 与 TLS 兼容性

构建当前源码要求 Go 1.27.5 或更高版本。

Go 1.27 构建要求 macOS 13 或更高版本。在 macOS 上，面向 Go 1.27 的构建在设置 `SSL_CERT_FILE` 或 `SSL_CERT_DIR` 时，会使用磁盘根证书与 Go 自身校验器替代系统钥匙串（Keychain）信任。陈旧或不完整的 CA 路径可能导致原本受信任的连接失败；取消设置继承的环境变量即可恢复钥匙串信任。mcli 配置的 `CAs` 目录中的证书仍会追加到所选根证书池中。

S3、Admin 与 alias 的 TLS 连接默认使用 Go 的密钥交换策略。`GODEBUG=tlsmlkem=0` 可临时兼容不支持 ML-KEM 的对端，且不会禁用证书校验或 ML-DSA 签名；若只需禁用 SecP 混合曲线并保留 X25519MLKEM768，可使用范围更窄的 `GODEBUG=tlssecpmlkem=0`。相关变更详见 [Go 1.27 发行说明](https://go.dev/doc/go1.27)。

## 快速开始

独立归档包与 Linux 软件包使用 `mcli` 命令：

```bash
mcli alias set local http://127.0.0.1:9000 ACCESS_KEY SECRET_KEY
mcli mb local/demo
mcli cp README.md local/demo/
mcli ls local/demo
```

容器保留用户熟悉的 `mc` 入口：

```bash
docker run --rm pgsty/mc:RELEASE.2026-12-26T00-00-00Z --version
docker run --rm pgsty/mc:RELEASE.2026-12-26T00-00-00Z alias ls
```

> [!WARNING]
> 生产环境应锁定具体版本而不是使用 `latest`，验证校验和，使用 TLS 与最小权限凭据，并先用非生产数据测试破坏性命令。

从源码构建：

```bash
git clone https://github.com/pgsty/mc.git
cd mc
make build
./mc --version
```

## 常用命令

脚本可以使用 `mcli --json ...` 或 `MC_JSON=true` 获取机器可读输出。启用 JSON
模式后，未知选项、无效的选项值和缺少必需命令参数会在标准输出返回 JSON 错误，
并以状态码 1 退出。请将 `--json` 放在命令之前：解析器遇到无效选项后，
不会继续解析后面的标志。显式指定 `--help` 或 `--version` 时仍显示供人阅读的内容。
`mcli --json admin user` 这类命令组在未指定子命令时，也会显示人类可读的帮助，
并以状态码 0 退出。

| 命令 | 用途 |
| :-- | :-- |
| `alias` | 配置凭据与服务端点 |
| `ls`、`tree`、`stat`、`du` | 检查存储桶、对象与本地文件 |
| `mb`、`rb` | 创建或删除存储桶 |
| `cp`、`get`、`put`、`mv`、`rm` | 传输与管理对象 |
| `mirror`、`diff`、`find` | 同步、比较与搜索数据 |
| `anonymous`、`share` | 管理匿名访问与临时 URL |
| `version`、`retention`、`legalhold`、`ilm` | 管理数据保护策略 |
| `replicate` | 配置存储桶复制 |
| `admin` | 运维兼容的 MinIO/Silo 服务端 |

运行 `mcli --help`、`mcli <command> --help`，或查阅[客户端命令参考](https://silo.pgsty.com/zh/reference/minio-mc/)了解完整命令集。

## 参与贡献

欢迎安全与依赖项更新、可复现缺陷修复、互操作测试、发布自动化、打包与文档改进。

Issue 与 Pull Request 应说明受影响的客户端与服务端版本、复现步骤、影响、预期行为、测试与兼容性说明。大型改动请先提交 Issue 讨论。

本项目不要求签署 CLA：贡献按项目许可证（AGPL-3.0-or-later，inbound=outbound）接收，贡献者保留自己的版权。每个提交都必须按照 [DCO](https://developercertificate.org/) 签署（`git commit -s`），详见 [`CONTRIBUTING.md`](CONTRIBUTING.md)。

## 贡献者

<!-- Generated by silo.pgsty.com/bin/contributors.py. -->

截至 **2026-12-01**，本仓库记录了 **7 位贡献者**。代码、PR、问题报告、评审和讨论均计入名册。金色头像环表示重要贡献。

<p align="center">
<a href="https://github.com/Vonng"><img src="https://silo.pgsty.com/images/contributors/Vonng.svg" width="60" height="60" alt="@Vonng" title="@Vonng — 维护 mcli 的修复、测试、打包与发行"></a>
<a href="https://github.com/mrjavadseydi"><img src="https://silo.pgsty.com/images/contributors/mrjavadseydi.svg" width="60" height="60" alt="@mrjavadseydi" title="@mrjavadseydi — 修复桶配额指标与 mcli 别名区域配置，贡献按访问频率分层的 ILM 与 S3 兼容分片上传列表方案"></a>
<a href="https://github.com/chenshi5012"><img src="https://silo.pgsty.com/images/contributors/chenshi5012.svg" width="60" height="60" alt="@chenshi5012" title="@chenshi5012 — 报告并修复 mcli mirror 遗漏空目录的问题"></a>
<a href="https://github.com/iTrooz"><img src="https://silo.pgsty.com/images/contributors/iTrooz.svg" width="60" height="60" alt="@iTrooz" title="@iTrooz — 为 mcli ls 添加按对象大小排序的功能"></a>
<a href="https://github.com/jakub-zeman-scala"><img src="https://silo.pgsty.com/images/contributors/jakub-zeman-scala.svg" width="48" height="48" alt="@jakub-zeman-scala" title="@jakub-zeman-scala — 更新 mcli 的 UBI 9 基础镜像摘要，并为服务端提交同类更新"></a>
<a href="https://github.com/MikeVL"><img src="https://silo.pgsty.com/images/contributors/MikeVL.svg" width="60" height="60" alt="@MikeVL" title="@MikeVL — 报告 resync 吞吐量溢出与 JSON 状态无输出，两项均在 mcli 20261026 修复"></a>
<a href="https://github.com/geraldcombs"><img src="https://silo.pgsty.com/images/contributors/geraldcombs.svg" width="48" height="48" alt="@geraldcombs" title="@geraldcombs — 建议 Windows 使用 ZIP 归档，已在维护的发布工具中采纳"></a>
</p>

[认领贡献者卡片](https://silo.pgsty.com/zh/about/contributors/) · [查看完整贡献记录](CONTRIBUTORS.md)

## 背景

上游 [`minio/mc`](https://github.com/minio/mc) 仓库在 2025 年最后一条开发线后归档。Pigsty 维护此分支，是因为 Silo 需要可复现的配套客户端发布渠道，而不能继续依赖已经归档的上游项目。

相关上游变化、替代方案评估与早期分支维护记录见以下文章：

| 文章 | 主题 |
| :-- | :-- |
| [MinIO已死](https://silo.pgsty.com/zh/blog/post/minio-is-dead/) | 上游项目与发行模式的变化 |
| [MinIO已死，谁能接盘？](https://silo.pgsty.com/zh/blog/post/minio-alternative/) | 可选替代方案评估 |
| [MinIO 已死，MinIO 复生](https://silo.pgsty.com/zh/blog/post/minio-resurrect/) | 建立服务端与客户端发行流水线 |
| [续命 MinIO：承诺兑现](https://silo.pgsty.com/zh/blog/post/minio-promise-kept/) | 初期安全与维护工作 |

## 许可证、署名与商标

客户端源码依据 [GNU Affero 通用公共许可证第 3 版或任何后续版本](LICENSE)分发。本分支衍生自 [`minio/mc`](https://github.com/minio/mc)：[`NOTICE`](NOTICE) 保留上游产品声明，[`CREDITS`](CREDITS) 记录所含第三方组件的许可证与声明，Git 历史记录下游修改。

MinIO 是 MinIO, Inc. 的商标；本文仅为标识上游项目与兼容谱系而使用该名称。Pigsty、Silo、`pgsty/mc` 与 `mcli` 均为独立社区项目，与 MinIO, Inc. 不存在隶属、背书或赞助关系。

门户另行发布项目的[许可证摘要](https://silo.pgsty.com/zh/about/license/)、[文档署名归属](https://silo.pgsty.com/zh/about/attribution/)与[商标声明](https://silo.pgsty.com/zh/about/trademark/)。
