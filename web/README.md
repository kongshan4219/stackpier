# StackPier Web

`web/` 是 StackPier 的 React + TypeScript 控制台，与 Go 后端在同一仓库维护。M6 第五阶段提供项目模板与历史清理、运行总览、服务器与监控、整机彻底删除、Docker 卷、二进制服务、systemd 常驻服务、定时任务、Docker Compose 及任务查询。

控制台采用 Supabase Design System 作为设计基准。页面布局、组件选用和交互细节见 [StackPier Web 设计规范](../docs/design-system.md)。

在「项目模板」中选择或拖入一个目录，确认上传后点击「立即扫描」登记版本。选择目录需要浏览器支持完整枚举，浏览器的目录选择器通常需要 HTTPS 或本机地址。模板的任何一层包含 `.history`、`.pruned`、`.stackpier-scan`、`.stackpier-lock` 或 `version.json` 都会导致整次上传被拒绝。版本页仅展示清单，不提供下载。

在模板列表点击「编辑文件」，搜索并选择工作目录中的已有文件。支持不超过 256 KiB 的 UTF-8 文本，包括未登记的文件和 `.env`。点击「保存文件」或在编辑框内按 `Ctrl+S` / `⌘S` 保存。文件已变化时，先复制需要保留的修改，再点击「重新读取」。保存后仍需「立即扫描」登记新版本，再按需部署工作负载。

编辑器显示行号并标出光标所在行。打开文件时按文件名识别 Shell、Python、PowerShell、JavaScript、TypeScript、Go、Java 等语言，以及 Dockerfile、YAML、JSON 等配置文件。没有匹配的文件名时，会尝试读取首行的解释器声明，例如 `#!/usr/bin/env python3`。底部显示识别结果，未识别的文件按纯文本编辑，仍显示行号。语法高亮在浏览器内完成，不执行脚本。

在模板列表点击「重命名」可同步修改管理机目录名。模板 ID、版本和工作负载绑定保持不变。所有已部署或保留数据的实例须在线，旧实例会先迁移身份文件。中断后检查连接并重试改名。请勿手动移动模板目录。

在 `web/` 下可用 `uv run --with playwright --with asyncssh python -B test/browser-projects.py` 验证打包版目录流程。默认使用 Playwright Chromium，可将环境变量 `STACKPIER_BROWSER` 设为 `chrome` 使用已安装的 Chrome。测试在临时目录构建后端并绑定回环地址，用浏览器私有目录替代系统文件对话框。

在同一目录执行 `uv run --with playwright --with asyncssh python -B test/browser-binary.py`，验证三类 systemd 负载的草稿、预览、部署、控制、中断恢复和卸载。定时任务覆盖日历规则、手动触发、执行中拒绝部署、暂停竞争和发布失败后的停用结果。使用打包版、临时回环 SSH/SFTP 和隔离目录。测试替代目标机的 systemd、日历解析、日志、宿主路径检查及 Linux 原子移动和目录刷盘操作。仍需在独立 Linux 目标机验收系统级行为。

在 `web/` 执行 `uv run --with playwright --with asyncssh python -B test/browser-compose.py`，验证打包版的混合项目、服务状态与日志、镜像准备失败、容器清理预览、发布失败、控制与保卷卸载。测试共用临时 SSH/SFTP 目标，使用模拟 Docker 命令和只读 Engine 响应。设置 `STACKPIER_TEST_COMPOSE` 为独立 Compose v2 可执行文件的绝对路径可用真实 `config --format json` 离线解析。实际构建、拉取、健康检查和卷操作另需 Linux 实机验收。

## 访问控制台

部署和联调打包版时，只需打开 StackPier 实例的站点地址。`/` 提供控制台，页面通过同一站点的 `/api/v1/*` 调用接口。

首次打开时，弹窗会提示输入该实例的访问密钥（`master_key`）。验证通过后才会加载业务数据。刷新或重开页面时会自动验证已保存的密钥；选择「退出会话」会清除密钥。生产版本不提供演示入口。

进入控制台后，按 `Ctrl+K` 或 `⌘K` 打开「快速跳转」，搜索页面、服务器、工作负载或项目模板。用上下方向键选择，按 Enter 打开，按 Esc 关闭。总览中的「资源趋势」可切换主机和时间范围。总览与服务器详情中的监控图均支持悬停、触摸曲线或聚焦后按左右方向键查看采样值。

「系统 → 系统更新」展示管理端版本和最近更新。点击「检查更新」读取最新正式版的 Markdown 发布说明，确认后升级。日志中只有无凭据的 HTTPS 链接可点击，图片仅显示替代文字。重启时保留页面等待重连即可。旧实例需先由管理员[安装更新服务](../README.md#在控制台更新管理端)。开发模式的只读演示使用样例发行和备份数据。

在「本机备份」中点击「查看备份」，可查看本机快照、占用空间和操作限制。删除和回滚均需单独确认。回滚会覆盖备份时间之后的平台数据，详情见[查看和恢复本机备份](../README.md#查看和恢复本机备份)。

工作负载列表可组合搜索、类型和「仅待部署」筛选，点击已部署版本可核对登记、同步和部署记录。项目模板支持「仅有更新」筛选，服务器存储支持按卷名搜索。服务器新建与编辑、部署预览和服务日志在右侧抽屉中打开，工作负载新建与编辑使用居中弹窗。

## 本地开发

使用 Node.js 22.12 或更新版本。从仓库根目录进入 `web/` 后执行本页的 npm 命令。

```bash
cd web
npm ci --include=dev
npm run dev
```

打开 <http://127.0.0.1:5173>。仅在开发模式下，可以从访问密钥弹窗进入只读演示，不连接真实后端。

使用 Vite 热更新调试界面时，开发服务器默认将 `/api/v1/*` 转发到 `http://127.0.0.1:8080`。若本次开发实例监听其他地址，可将 `.env.example` 复制为 `.env.local` 并设置 `STACKPIER_API_TARGET`，然后重启 Vite。

## 构建

```bash
npm run check
npm run build
npm run preview
```

`npm run build` 包含类型检查，本地构建产物位于 `web/dist/`。发布内嵌控制台的流程见[维护者本地发布](../README.md#维护者本地发布)。验收测试版时，由用户先发布并在测试机安装对应的 `vX.Y.Z-pre`，再按[测试说明](test/README.md)验证。
