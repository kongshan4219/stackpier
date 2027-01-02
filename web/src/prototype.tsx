import { createBackupApi } from "./prototype-backups";

const scenes = new Map([
  ["normal", "常规"], ["empty", "空数据"], ["readonly", "只读"],
  ["error", "读取失败"], ["failed", "执行失败"], ["slow", "慢加载"],
]);

export function startPrototype() {
  const requested = new URLSearchParams(location.search).get("scene") ?? "";
  const scene = scenes.has(requested) ? requested : "normal";
  if (!location.hash) history.replaceState(null, "", "#/backups/plans");
  return {
    api: createBackupApi(scene),
    readOnly: scene === "readonly",
    controls: <select className="button" style={{ width: "auto", flexShrink: 0 }} aria-label="备份原型场景" title="仅模拟备份管理，切换场景会重置数据"
      value={scene} onChange={event => {
        const next = event.target.value;
        if (next === "reset") {
          history.replaceState(null, "", "#/backups/plans");
          location.reload();
        }
        else location.assign("?scene=" + next + "#/backups/plans");
      }}>
      {Array.from(scenes, ([key, label]) => <option key={key} value={key}>原型 · {label}</option>)}
      <option value="reset">重置当前场景</option>
    </select>,
  };
}
