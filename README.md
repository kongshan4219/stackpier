# StackPier Web

StackPier 的独立 Web 前端，负责 M5 交互原型、Web 应用和 API 联调。阶段范围和当前状态见 [M5 前端交付](docs/m5.md)，开发流程和项目约定见 [文档目录](docs/README.md)。

## 本地开发

使用 Node.js 22.12 或更新版本。

```bash
npm ci --include=dev
npm run dev
```

打开 <http://127.0.0.1:5173>。启动同级 `stackpier` 后端后，可以在页面上重新检查连接。开发服务器将 `/api/v1/*` 转发到 `http://127.0.0.1:8080`。若后端地址不同，将 `.env.example` 复制为 `.env.local`，修改 `STACKPIER_API_TARGET` 后重启 Vite。

## 构建

```bash
npm run check
npm run build
npm run preview
```

`npm run build` 包含类型检查，构建产物位于 `dist/`。生产部署时，从同一站点提供这些静态文件，并将 `/api/v1/*` 转发到 StackPier 后端。
