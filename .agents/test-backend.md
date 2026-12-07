# StackPier 后端测试实例

| 项目 | 值 |
| --- | --- |
| 后端版本 | `d28c0b0`（Linux amd64，已核对运行中二进制的 Git 修订） |
| HTTP 地址 | `http://192.168.5.254:18081` |
| 公开健康检查 | `GET /api/v1/health`，预期返回 HTTP `200` 和 `{"data":{"status":"ok"}}` |
| 部署目录 | `192.168.5.254:/opt/stackpier-test` |
| 服务 | systemd 用户服务 `stackpier-test.service`，已配置开机启动 |
| 数据 | 独立 SQLite 数据库及其 WAL 位于部署目录内，成品目录为 `/opt/stackpier-test/data/artifacts/` |
| 联调凭据 | `master_key` 位于服务器的 `/opt/stackpier-test/config.json`，文件权限为 `0600` |

## 前端联调

在前端仓库的 `.env.local` 中设置以下值，再启动或重启 `npm run dev`。浏览器继续请求同源 `/api/v1/*`，由 Vite 转发到测试实例。

```dotenv
STACKPIER_API_TARGET=http://192.168.5.254:18081
```

鉴权接口通过 `Authorization: Bearer <master_key>` 接收主密钥。需要鉴权时，通过当前联调会话取得测试凭据并仅用于请求。接口契约见 [前端 Agent 对接文档](frontend-integration.md)。

后端应用数据使用独立测试目录。服务日志可在服务器上用 `journalctl --user -u stackpier-test.service` 查看。工作负载部署产生的文件和运行时资源位于目标服务器，按该服务器的 `managed_root` 和运行时配置管理。
