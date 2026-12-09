# StackPier 后端空库测试实例

## 当前验收入口

控制台地址为 `http://192.168.5.211:8080/`。从开发机访问首页返回 HTTP `200`，浏览器可进入 StackPier 总览；同源 `GET /api/v1/health` 返回 HTTP `200` 和 `{"data":{"status":"ok"}}`。本地运行 Vite 时，在 `.env.local` 中设置 `STACKPIER_API_TARGET=http://192.168.5.211:8080`。

由用户提前手动发布标题为 `test` 的版本，并在测试机安装该版本。直接打开测试实例地址，使用后端内嵌的控制台及同源 `/api/v1/*`，无需代理到生产，也不需要单独部署静态资源。未安装时标记待验，不用旧实例的结果代替。

首次访问在弹窗中输入测试实例的访问密钥；退出后应清除浏览器保存的凭据。发布版没有演示入口。只有本地开发时可从弹窗进入只读演示，演示不能用于验收真实 API。

## 历史实例记录

| 项目 | 值 |
| --- | --- |
| 后端版本 | `9662eca`（Linux amd64，已核对部署二进制的 SHA-256） |
| HTTP 地址 | `http://192.168.5.211:18081`（绑定新机内网地址） |
| 公开健康检查 | `GET /api/v1/health`，预期返回 HTTP `200` 和 `{"data":{"status":"ok"}}` |
| 部署目录 | `192.168.5.211:/opt/stackpier-test` |
| 服务 | systemd 系统服务 `stackpier-test.service`，以 `stackpier-test` 账号运行，已配置开机启动 |
| 数据 | 独立 SQLite 数据库及其 WAL 位于部署目录内，成品目录为 `/opt/stackpier-test/data/artifacts/` |
| 测试目标机 | `192.168.5.213:22`，SSH 用户 `root`，使用密码认证 |
| 联调凭据 | 开发机使用 `.agents/test-backend.local.md` 中的主密钥和 SSH 密码。服务端 `master_key` 位于 `/opt/stackpier-test/config.json`，文件权限为 `0600` |

### 当时的联调方式（历史记录，非当前验收步骤）

先从开发机访问上述健康检查。新机上已验证 HTTP `200`；当前代理路由下，开发机直连 `18081` 超时，不能仅凭新机本机健康认定前端已连通。

开发机可达时，在前端仓库的 `.env.local` 中设置以下值，再启动或重启 `npm run dev`。浏览器继续请求同源 `/api/v1/*`，由 Vite 转发到测试实例。

```dotenv
STACKPIER_API_TARGET=http://192.168.5.211:18081
```

在前端点击「连接后端」，输入本地联调记录中的 `master_key`。直接调用鉴权接口时，通过 `Authorization: Bearer <master_key>` 发送主密钥。添加测试目标机时，在服务器表单中填写上表的 SSH 地址和用户，并使用本地联调记录中的密码。接口契约见 [前端 Agent 对接文档](frontend-integration.md)。

后端应用数据使用独立测试目录。服务日志可在服务器上用 `journalctl -u stackpier-test.service` 查看。工作负载部署产生的文件和运行时资源位于目标服务器，按该服务器的 `managed_root` 和运行时配置管理。
