# StackPier Web

StackPier 的独立 Web 前端，负责 M5 交互原型、Web 应用和 API 联调。控制台包含运行总览、服务器与监控、工作负载、成品库、服务器存储和任务记录。四类工作负载都支持在部署时从后端同步文件或目录。可在任务详情查看逐目标结果，在「服务器存储」查看映射目标和 Docker 卷。

## 访问控制台

打开 StackPier 后端的地址即可访问内嵌控制台。页面与 `/api/v1/*` 同源，无需单独部署静态文件或配置到生产 API 的代理。

首次打开时，弹窗会提示输入该实例的访问密钥（`master_key`）。验证通过后才会加载业务数据。刷新或重开页面时会自动验证已保存的密钥；选择「退出会话」会清除密钥。生产版本不提供演示入口。

## 本地开发

使用 Node.js 22.12 或更新版本。

```bash
npm ci --include=dev
npm run dev
```

打开 <http://127.0.0.1:5173>。仅在开发模式下，可以从访问密钥弹窗进入只读演示，不连接真实后端。

开发服务器将 `/api/v1/*` 转发到 `http://127.0.0.1:8080`。本地开发需要连接其他隔离后端时，将 `.env.example` 复制为 `.env.local`，修改 `STACKPIER_API_TARGET` 后重启 Vite。

## 构建

```bash
npm run check
npm run build
npm run preview
```

`npm run build` 包含类型检查，构建产物位于 `dist/`。验收内嵌控制台时，由用户提前手动发布标题为 `test` 的版本，并在测试机安装该版本，再按[测试说明](test/README.md)验证。
