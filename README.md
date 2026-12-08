# StackPier（栈桥）

个人自用的多服务器监控与工作负载管理后端。

## 当前范围与边界

- 本仓库交付 **Go + SQLite 后端**，通过 HTTP API、任务入口和自动化测试独立验收。
- 已实现服务器监控、四类工作负载管理、Docker 卷管理，以及 M5 的部署文件同步与映射目标管理。浏览器中可按方法或路径筛选接口，见[已实现功能清单](docs/implemented-features.html)。
- 独立前端项目依据[HTTP API 协议规范](docs/spec/api-protocol-spec.md)自行安排开发与联调，可参考[前端对接说明](.agents/frontend-integration.md)。
- **权威合同**：产品需求、系统架构、技术规范与验收标准以本仓库 `docs/` 正式主题文档为唯一权威来源。

## 文档入口

| 入口 | 内容 |
| --- | --- |
| [开发规范](AGENTS.md) | 全局约束、强制完成门与按任务阅读入口。 |
| [文档目录](docs/README.md) | 按任务阅读路线、工程规范、业务主题索引与过程稿说明。 |
| [开发流程](docs/development-workflow.md) | 需求与决策、开工阅读、实现变更与验收交付。 |
| [工作区与版本管理](docs/workspace.md) | 隔离资源、分支与提交类型、首次提交与收尾核验。 |
| [规范维护](docs/documentation.md) | 文档分层、子目录 `README.md` / `AGENTS.md` 与过程稿同步规则。 |

首次阅读顺序：`AGENTS.md` → `docs/README.md` → 当前任务对应的主题文档、目标目录的 `README.md` / `AGENTS.md` 与相邻测试。

## 本地开发与验收命令

本地开发使用 Go 1.26.0 或更高版本，命令在仓库根目录执行。

- **默认配置文件位置**：程序固定使用二进制可执行文件同目录下的 `config.json`（不提供 CLI 参数或环境变量覆盖路径）；首次启动且文件缺失时会自动创建默认配置并生成 32 字节随机十六进制 `master_key`，日志仅输出配置文件路径与脱敏摘要。

```bash
# 运行全量自动化测试（禁用测试缓存）
go test ./... -count=1

# 静态检查
go vet ./...

# 本地构建后端二进制
go build ./cmd/stackpier

# 零 CGO 交叉编译 Linux amd64 二进制
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build ./cmd/stackpier
```
