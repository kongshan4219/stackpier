# StackPier Web

StackPier 的独立 Web 前端，负责 M5 交互原型、Web 应用和 API 联调。控制台包含运行总览、服务器与监控、工作负载、成品库、服务器存储和任务记录。四类工作负载都支持在部署时从后端同步文件或目录。可在任务详情查看逐目标结果，在「服务器存储」查看映射目标和 Docker 卷。

## 本地开发

使用 Node.js 22.12 或更新版本。

```bash
npm ci --include=dev
npm run dev
```

打开 <http://127.0.0.1:5173> 即可浏览只读演示。使用真实数据时，点击右上角「连接后端」并输入该实例的 `master_key`。连接成功后，主密钥保存在当前浏览器的本地存储中。刷新页面或再次打开同一地址时，前端会重新验证密钥并恢复连接。点击「断开连接」或后端拒绝已保存的密钥时，前端会清除该密钥。

开发服务器将 `/api/v1/*` 转发到 `http://127.0.0.1:8080`。连接内网测试实例或其他地址时，将 `.env.example` 复制为 `.env.local`，修改 `STACKPIER_API_TARGET` 后重启 Vite。

## 构建

```bash
npm run check
npm run build
npm run preview
```

`npm run build` 包含类型检查，构建产物位于 `dist/`。生产部署时，从同一站点提供这些静态文件，并将 `/api/v1/*` 转发到 StackPier 后端。
