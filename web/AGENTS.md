# StackPier Web

本仓库负责 StackPier 的 M5 交互原型、Web 前端和 HTTP API 联调。后端在同级 `../stackpier`。

- 启动和构建命令见 [README](README.md)。提交前运行 `npm run build`。界面改动在浏览器验证，接口改动按需联调，结果简要写在交付说明里。
- 修改 API 客户端、表单或状态时，查阅 [前端 Agent 对接文档](.agents/frontend-integration.md)，并按后端版本核对 `../stackpier/docs/spec/` 和 `../stackpier/internal/api/`。
- 内网实例与代理配置见 [后端测试实例](.agents/test-backend.md)。主密钥和远端凭据仅用于对应请求或表单，避免写入源码、构建环境变量或日志。

## Git 管理

- 开工前检查当前分支和 `git status --short --branch`，保留已有改动。新任务默认建 `<类型>/<简述>` 分支，例如 `feat/server-list`，续作沿用原分支。需要并行隔离时再使用 worktree。
- 有文件改动的任务完成后，暂存本次改动并核对 `git diff --cached`，以 `type(scope): 中文摘要` 创建本地提交。
- 合并和推送按本次任务授权执行。核对改动完整合入后，清理对应的本地任务分支和已停用的 worktree。
