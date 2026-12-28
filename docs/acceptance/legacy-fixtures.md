# 历史 M3–M5 夹具边界

当前正式产品为 **M6 项目模板 + M7–M10**。旧 M3 单文件成品、M5 `data_mappings` 和独立映射目标、Docker 卷管理均不属于生产接口。不得依据历史实现恢复这些入口。

| 边界 | 当前实现 | 历史证据 |
| --- | --- | --- |
| HTTP | `RegisterSystemdRoutes` 仅登记项目模板、现行工作负载与任务接口 | `internal/api/*m5_fixture_test.go` 中的 `RegisterM5FixtureRoutes`，仅编入 API 测试 |
| 初始化 | `systemd.New` / `Runtime.Start`，总是项目模板 | `NewM5Fixture` / `StartM5Fixture`，显式历史构造 |
| 异步执行 | `Operations.Run` 固定 M6/M7 分派 | `operations_m5_fixture.go`、`RunM5Fixture`；旧状态查询、日志、映射恢复 callback 仅由夹具安装 |
| 控制台 | `instance-workloads.tsx`、项目模板、服务器文件管理 | M3/M5 旧页面与专用测试已退出，不再进入 Web 源码 |
| 数据兼容 | 当前 `store.Open`、M6 以后迁移和历史记录保留 | `OpenM5Fixture` 生成旧版测试库；旧卷删除写入/读取回执仅用于历史数据库测试 |

发布验收必须从当前 `cmd/stackpier` 或 `systemd.New` 的正常入口进行。旧 M5 夹具仍可用于验证之前的迁移、权限和故障证据，但其通过不代表现行 M6 业务通过。保留历史数据库迁移 SQL 和记录，不将本次源代码收敛变成数据清理；其余 M5 专用驱动和解析器目前只为历史测试或与当前驱动共享的原语保留。未来移除前应先证明生产调用不存在并迁移有价值的兼容测试。

现行卸载安全测试见 `TestM6ComposeRemovalPreservesVolumes`、`TestComposeGoFullRemovalRefusesMountedOrReferencedDirectory`、`TestM6RuntimeRoutes`。根 SSH、业务备份和恢复、实际目录保护不受此清理影响。
