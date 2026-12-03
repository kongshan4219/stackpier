import { StrictMode, useEffect, useState } from "react";
import { createRoot } from "react-dom/client";
import "./styles.css";

const healthPath = "/api/v1/health";

const statusLabels = {
  checking: "正在检查",
  connected: "后端已连接",
  unavailable: "无法连接后端",
};

async function checkHealth(signal: AbortSignal): Promise<boolean> {
  const response = await fetch(healthPath, { cache: "no-store", signal });
  if (!response.ok) return false;

  const body: unknown = await response.json();
  return (
    typeof body === "object" &&
    body !== null &&
    "data" in body &&
    typeof body.data === "object" &&
    body.data !== null &&
    "status" in body.data &&
    body.data.status === "ok"
  );
}

function App() {
  const [status, setStatus] = useState<keyof typeof statusLabels>("checking");
  const [attempt, setAttempt] = useState(0);

  useEffect(() => {
    const controller = new AbortController();
    const signal = AbortSignal.any([controller.signal, AbortSignal.timeout(5_000)]);

    checkHealth(signal)
      .catch(() => false)
      .then((healthy) => {
        if (!controller.signal.aborted) {
          setStatus(healthy ? "connected" : "unavailable");
        }
      });

    return () => controller.abort();
  }, [attempt]);

  return (
    <main className="panel">
      <header className="heading">
        <h1>StackPier</h1>
        <p>服务器监控与工作负载管理</p>
      </header>
      <section className="health" aria-labelledby="health-heading">
        <div>
          <h2 id="health-heading">后端连接</h2>
          <code>{healthPath}</code>
        </div>
        <p className="status" role="status" data-state={status}>
          <span className="status-dot" aria-hidden="true" />
          {statusLabels[status]}
        </p>
        <button
          type="button"
          disabled={status === "checking"}
          onClick={() => {
            setStatus("checking");
            setAttempt((previous) => previous + 1);
          }}
        >
          重新检查
        </button>
      </section>
    </main>
  );
}

createRoot(document.getElementById("root")!).render(
  <StrictMode>
    <App />
  </StrictMode>,
);
