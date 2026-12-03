# StackPier Web

本仓库负责 StackPier 的 M5 交互原型、Web 前端和 HTTP API 联调。后端在同级 `../stackpier`。

| 任务 | 阅读入口 |
| --- | --- |
| 了解项目范围、启动命令或文档归属 | [README](README.md)、[文档目录](docs/README.md) |
| 修改文件前确定范围、约定与验收 | [开发流程](docs/development-workflow.md) |
| 开工、提交、合并或操作联调资源 | [工作区与版本管理](docs/workspace.md) |
| 修改 API 客户端、表单、状态或联调流程 | [前端 Agent 对接文档](.agents/frontend-integration.md)，并按后端版本核对 `../stackpier/docs/spec/` 和 `../stackpier/internal/api/` |
| 查询内网实例或配置开发代理 | [后端测试实例](.agents/test-backend.md) |

主密钥和远端凭据只在对应的调用或表单流程中使用，避免写入源码、构建环境变量或日志。
