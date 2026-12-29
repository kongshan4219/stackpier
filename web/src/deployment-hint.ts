import type { ProjectWorkload } from "./instance-editor";

type DeploymentStatus = Pick<ProjectWorkload, "start_block_reason" | "has_pending_changes" | "latest_version" | "deployed_version">;

/** Presentation only: launch restrictions still come exclusively from the backend. */
export function deploymentHint(item: DeploymentStatus): string | null {
  if (item.start_block_reason) return "需重新部署";
  const { latest_version: latest, deployed_version: deployed } = item;
  const templateUpdate = latest != null && deployed != null && latest > deployed;
  const hints = [
    templateUpdate && "模板有更新",
    item.has_pending_changes && "配置待部署",
  ].filter(Boolean);
  return hints.length ? hints.join(" · ") : null;
}
