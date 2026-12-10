# StackPier Web

`web/` 是 StackPier 的 React + TypeScript 控制台，与 Go 后端在同一仓库维护。控制台包含运行总览、服务器与监控、工作负载、成品库、服务器存储和任务记录。四类工作负载都支持在部署时从后端同步文件或目录。可在任务详情查看逐目标结果，在「服务器存储」查看映射目标和 Docker 卷。

## 访问控制台

部署和联调打包版时，只需打开 StackPier 实例的站点地址。`/` 提供控制台，页面通过同一站点的 `/api/v1/*` 调用接口。

首次打开时，弹窗会提示输入该实例的访问密钥（`master_key`）。验证通过后才会加载业务数据。刷新或重开页面时会自动验证已保存的密钥；选择「退出会话」会清除密钥。生产版本不提供演示入口。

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
