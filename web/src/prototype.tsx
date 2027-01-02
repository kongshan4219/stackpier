import { createBackupApi } from "./prototype-backups";

const scenes = new Map([
  ["normal", "常规"], ["empty", "空数据"], ["readonly", "只读"],
  ["error", "读取失败"], ["partial", "局部失败"], ["failed", "执行失败"], ["slow", "慢加载"],
  ["legacy", "旧版存储"], ["review", "恢复待核实"],
  ["update-unavailable", "更新不可用"], ["update-incompatible", "版本不兼容"],
  ["update-rollback", "自动回滚"], ["update-recovery", "人工恢复"],
]);

export function startPrototype() {
  const requested = new URLSearchParams(location.search).get("scene") ?? "";
  const scene = scenes.has(requested) ? requested : "normal";
  if (!location.hash) {
    history.replaceState(null, "", scene === "legacy" ? "#/backups/storage" :
      scene === "partial" ? "#/overview" :
      scene.startsWith("update-") ? "#/system-update" : "#/backups/plans");
  }
  return {
    api: createBackupApi(scene),
    readOnly: scene === "readonly",
    controls: <select className="button" style={{ width: "auto", flexShrink: 0 }} aria-label="原型场景" title="合成数据，切换场景会重置所有改动"
      value={scene} onChange={event => {
        const next = event.target.value;
        const module = location.hash.split("/")[1];
        const target = next.startsWith("update-") ? "#/system-update" :
          module === "system-update" ? "#/system-update" :
          next === "legacy" ? "#/backups/storage" :
          next === "partial" ? "#/overview" :
          ["overview", "servers", "workloads", "project-templates", "certificates", "dns", "tasks", "system-settings"].includes(module) ? "#/" + module : "#/backups/plans";
        try {
          for (const key of Object.keys(localStorage)) {
            if (key.startsWith("stackpier.template-operation")) localStorage.removeItem(key);
          }
        } catch { /* Storage may be unavailable. */ }
        if (next === "reset") {
          history.replaceState(null, "", target);
          location.reload();
        }
        else location.assign("?scene=" + next + target);
      }}>
      {Array.from(scenes, ([key, label]) => <option key={key} value={key}>原型 · {label}</option>)}
      <option value="reset">重置当前场景</option>
    </select>,
  };
}
