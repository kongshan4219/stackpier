# StackPier Web

StackPier 的独立 Web 前端，负责 M5 交互原型、Web 应用和 API 联调。初版包含运行总览、服务器与监控、工作负载、成品库、Docker 卷管理和任务记录。

## 本地开发

使用 Node.js 22.12 或更新版本。

```bash
npm ci --include=dev
npm run dev
```

打开 <http://127.0.0.1:5173> 即可浏览只读演示。使用真实数据时，点击右上角「连接后端」并输入该实例的 `master_key`。主密钥保存在当前页面的内存中，刷新页面后需重新连接。

开发服务器将 `/api/v1/*` 转发到 `http://127.0.0.1:8080`。连接内网测试实例或其他地址时，将 `.env.example` 复制为 `.env.local`，修改 `STACKPIER_API_TARGET` 后重启 Vite。

## 构建

```bash
npm run check
npm run build
npm run preview
```

`npm run build` 包含类型检查，构建产物位于 `dist/`。生产部署时，从同一站点提供这些静态文件，并将 `/api/v1/*` 转发到 StackPier 后端。
