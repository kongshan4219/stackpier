export interface Envelope<T> {
  data: T;
  meta?: { total: number; summary?: { total: number; expired: number; expiring: number; needs_attention: number }; directories?: string[]; max_artifact_size_bytes?: number };
}

export type Api = <T>(path: string, options?: RequestInit) => Promise<Envelope<T>>;

export class ApiError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
    readonly details?: Record<string, unknown>,
  ) {
    super(message);
    this.name = "ApiError";
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

export function jsonBody(body: object): RequestInit {
  return {
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(body),
  };
}

export function makeApi(token?: string, onUnauthorized?: () => void, sessionSignal?: AbortSignal): Api {
  return async <T>(path: string, options: RequestInit = {}): Promise<Envelope<T>> => {
    const headers = new Headers(options.headers);
    if (!headers.has("Accept")) headers.set("Accept", "application/json");
    if (token) headers.set("Authorization", "Bearer " + token);
    const signal = sessionSignal && options.signal
      ? AbortSignal.any([sessionSignal, options.signal])
      : sessionSignal ?? options.signal;

    let response: Response;
    try {
      response = await fetch("/api/v1" + path, {
        ...options,
        headers,
        signal,
        cache: "no-store",
        redirect: "manual",
      });
    } catch (error) {
      if (signal?.aborted) throw error;
      throw new ApiError(0, "NETWORK_ERROR", "无法访问 StackPier 服务，请检查网络或稍后重试。");
    }

    if (response.type === "opaqueredirect" || (response.status >= 300 && response.status < 400)) {
      throw new ApiError(response.status, "UNEXPECTED_REDIRECT", "API 请求被重定向，请检查站点配置并核对操作结果。");
    }
    if (response.status === 401) onUnauthorized?.();
    const accept = headers.get("Accept") ?? "";
    const isBinaryDownload = accept === "application/octet-stream" || accept.includes("application/gzip") || accept.includes("application/x-tar");
    if (isBinaryDownload && response.ok &&
        /^attachment\b/i.test(response.headers.get("Content-Disposition") ?? "") && response.body) {
      return { data: response as T };
    }
    const mediaType = response.headers.get("Content-Type")?.split(";", 1)[0].trim().toLowerCase();
    if (response.ok && headers.get("Accept") === "application/x-pem-file" && mediaType === "application/x-pem-file") {
      return { data: response as T };
    }
    const payload: unknown = mediaType === "application/json" || mediaType?.endsWith("+json")
      ? await response.json().catch(() => undefined)
      : undefined;
    if (!response.ok) {
      const error = isRecord(payload) && isRecord(payload.error) ? payload.error : undefined;
      const code = typeof error?.code === "string" ? error.code : "HTTP_ERROR";
      const allow = response.status === 405 && response.headers.get("Allow");
      const fallback = allow ? `接口不支持此请求方法（HTTP 405），允许的方法为 ${allow}。` : `后端请求失败（HTTP ${response.status}）。`;
      const message = typeof error?.message === "string" ? error.message : fallback;
      throw new ApiError(response.status, code, message, isRecord(error?.details) ? error.details : undefined);
    }
    if (!isRecord(payload) || !("data" in payload)) {
      throw new ApiError(response.status, "INVALID_RESPONSE", "接口响应格式异常，请检查 StackPier 服务状态。");
    }
    return payload as unknown as Envelope<T>;
  };
}
