# StackPier 后端测试实例

| 项目 | 值 |
| --- | --- |
| 后端版本 | `9662eca`（Linux amd64，已核对部署二进制的 SHA-256） |
| HTTP 地址 | `http://192.168.5.211:18081`（绑定新机内网地址） |
| 公开健康检查 | `GET /api/v1/health`，预期返回 HTTP `200` 和 `{"data":{"status":"ok"}}` |
| 部署目录 | `192.168.5.211:/opt/stackpier-test` |
| 服务 | systemd 系统服务 `stackpier-test.service`，以 `stackpier-test` 账号运行，已配置开机启动 |
| 数据 | 独立 SQLite 数据库及其 WAL 位于部署目录内，成品目录为 `/opt/stackpier-test/data/artifacts/` |
| 联调凭据 | `master_key` 位于服务器的 `/opt/stackpier-test/config.json`，文件权限为 `0600` |

## 前端联调

先从开发机访问上述健康检查。新机上已验证 HTTP `200`；当前代理路由下，开发机直连 `18081` 超时，不能仅凭新机本机健康认定前端已连通。

开发机可达时，在前端仓库的 `.env.local` 中设置以下值，再启动或重启 `npm run dev`。浏览器继续请求同源 `/api/v1/*`，由 Vite 转发到测试实例。

```dotenv
STACKPIER_API_TARGET=http://192.168.5.211:18081
```

鉴权接口通过 `Authorization: Bearer <master_key>` 接收主密钥。需要鉴权时，通过当前联调会话取得测试凭据并仅用于请求。接口契约见 [前端 Agent 对接文档](frontend-integration.md)。

后端应用数据使用独立测试目录。服务日志可在服务器上用 `journalctl -u stackpier-test.service` 查看。工作负载部署产生的文件和运行时资源位于目标服务器，按该服务器的 `managed_root` 和运行时配置管理。
