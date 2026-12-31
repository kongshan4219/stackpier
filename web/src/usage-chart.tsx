import { useId, useState, type PointerEvent } from "react";
import type { Api } from "./api";
import { loadLabel, percentLabel, ranges, resources, useMetricHistory, type HistoryRange } from "./metrics";
import type { Server } from "./types";
import { Empty, ErrorNotice, formatDate, Icon } from "./ui";

type History = NonNullable<ReturnType<typeof useMetricHistory>["data"]>;
const overviewSeries = resources.slice(0, 2);

export function UsageChart({ api, servers, refresh }: {
  api: Api; servers: Server[]; refresh: number;
}) {
  const [choice, choose] = useState("");
  const [range, setRange] = useState(ranges[0]);
  const server = servers.find(s => s.id === choice)
    ?? servers.find(s => s.monitor_enabled && s.status === "online") ?? servers[0];

  return <section className="panel usage" aria-label="资源趋势">
    <header className="panel-header">
      <h2>资源趋势</h2>
      <select aria-label="监控服务器" value={server.id} onChange={event => choose(event.target.value)}>
        {servers.map(s => <option key={s.id} value={s.id}>{s.name}</option>)}
      </select>
      <div className="segments" role="group" aria-label="时间范围">
        {ranges.map(item => <button key={item.step} onClick={() => setRange(item)} aria-pressed={item === range}>
          {item.label.replace("最近 ", "")}
        </button>)}
      </div>
    </header>
    <ChartQuery key={server.id + ":" + range.step} api={api} server={server} range={range} refresh={refresh} />
  </section>;
}

function ChartQuery({ api, server, range, refresh }: { api: Api; server: Server; range: HistoryRange; refresh: number }) {
  const path = "/servers/" + encodeURIComponent(server.id);
  const { data, loading, error, reload } = useMetricHistory(api, path, range, refresh);
  if (error) return <div className="chart-message"><ErrorNotice error={error} />
    <button className="button" onClick={reload}>重新读取</button></div>;
  if (!data?.samples.length) return <Empty title={loading ? "正在读取监控历史…" : "此时间范围内暂无样本"}>
    {!loading && <a className="text-link" href={"#" + path}>查看服务器详情<Icon name="arrow-right" size={15} /></a>}
  </Empty>;
  return <MetricChart key={data.to} data={data} gap={Math.max(range.step, server.monitor_interval_sec) * 2500} />;
}

export function MetricChart({ data, gap, resource, showTimeAxis = false }: { data: History; gap: number; resource?: typeof resources[number]; showTimeAxis?: boolean }) {
  const id = useId();
  const series = resource ? [resource] : overviewSeries;
  const [cursor, setCursor] = useState<number>();
  const { samples, to } = data;
  const from = Math.min(data.from, samples[0].time);
  const span = Math.max(1, to - from);
  const x = (time: number) => 100 * (time - from) / span;
  const last = samples.length - 1;
  const index = Math.min(cursor ?? last, last);
  const current = samples[index];
  const date = formatDate(current.sample.collected_at);
  const values = resource ? samples.map(p => resource.read(p.sample)).filter(value => value !== null) : [];
  const label = (r: typeof resources[number], value: number | null) => r.unit === "load" ? loadLabel(value) : percentLabel(value);
  const maxValue = resource?.unit === "load" ? Math.max(1, ...values) : 100;
  // Load average is an absolute count, not a percentage; let the scale grow beyond 100.
  const maxAxis = resource?.unit === "load" ? Math.ceil(maxValue / Math.pow(10, Math.floor(Math.log10(maxValue)))) * Math.pow(10, Math.floor(Math.log10(maxValue))) : 100;
  const position = (value: number) => value * 100 / maxAxis;
  const summary = values.length && resource ? `最低 ${label(resource, Math.min(...values))}，最高 ${label(resource, Math.max(...values))}` : "暂无有效数据";
  const tickCount = showTimeAxis ? 5 : 7;
  const ticks = resource && !showTimeAxis ? [] : Array.from({ length: tickCount }, (_, i) => formatDate(new Date(from + i * span / (tickCount - 1)).toISOString()));

  function pointAt(event: PointerEvent<HTMLDivElement>) {
    const rect = event.currentTarget.getBoundingClientRect();
    const ratio = (event.clientX - rect.left) / rect.width;
    const time = from + span * ratio;
    setCursor(samples.reduce((best, point, i) => Math.abs(point.time - time) < Math.abs(samples[best].time - time) ? i : best, 0));
  }

  return <div className={resource ? "chart mini-chart" : "chart"}>
    {resource && <p className="trend-summary" role={values.length ? "img" : undefined}
      aria-label={values.length ? resource.label + (resource.unit === "load" ? "趋势，" : "使用率趋势，") + summary : undefined}>{summary}</p>}
    <div className="chart-legend">
      {series.map(r => <span key={r.key} data-line={r.key}>{r.label}<strong>{label(r, r.read(current.sample))}</strong></span>)}
      <time dateTime={current.sample.collected_at}>{date}</time>
    </div>
    {(!resource || values.length > 0) && <div className="chart-area" role="slider" tabIndex={0}
      aria-label={resource ? "查看 " + resource.label + " 历史采样" : "查看历史采样"} aria-valuemin={0} aria-valuemax={last}
      aria-valuenow={index} aria-valuetext={[date, ...series.map(r => r.label + " " + label(r, r.read(current.sample)))].join("，")}
      onKeyDown={event => {
        if (event.key === "ArrowLeft" || event.key === "ArrowDown") setCursor(Math.max(0, index - 1));
        else if (event.key === "ArrowRight" || event.key === "ArrowUp") setCursor(Math.min(last, index + 1));
        else if (event.key === "Home") setCursor(0);
        else if (event.key === "End") setCursor(last);
        else return;
        event.preventDefault();
      }}
      onBlur={() => setCursor(undefined)}
      onPointerDown={pointAt} onPointerMove={pointAt}
      onPointerLeave={event => { if (event.pointerType === "mouse") setCursor(undefined); }}>
      {(resource && !showTimeAxis ? [0, 50, 100] : [0, 25, 50, 75, 100]).map(value => <div className="chart-rule" key={value} style={{ bottom: value + "%" }}><span>{resource?.unit === "load" ? loadLabel(value * maxAxis / 100) : value + "%"}</span></div>)}
      {series.map(resource => {
        // Keep gaps and single samples visible, including when a capacity is unknown.
        const parts: { time: number; value: number }[][] = [];
        let previous: number | undefined;
        for (const { time, sample } of samples) {
          const value = resource.read(sample);
          if (value === null) { previous = undefined; continue; }
          if (previous === undefined || time - previous > gap) parts.push([]);
          parts.at(-1)!.push({ time, value });
          previous = time;
        }
        const value = resource.read(current.sample);
        return <div key={resource.key} data-line={resource.key}>
          <svg viewBox="0 0 100 100" preserveAspectRatio="none" aria-hidden="true">
            <defs><linearGradient id={id + resource.key} x2="0" y2="1">
              <stop stopColor="currentColor" stopOpacity=".24" />
              <stop offset="1" stopColor="currentColor" stopOpacity=".02" />
            </linearGradient></defs>
            {parts.map((part, i) => {
              const points = part.map(p => x(p.time) + "," + (100 - position(p.value))).join(" ");
              return <g key={i}>
                <polygon fill={"url(#" + id + resource.key + ")"} points={x(part[0].time) + ",100 " + points + " " + x(part.at(-1)!.time) + ",100"} />
                <polyline fill="none" stroke="currentColor" strokeWidth="1.8" strokeLinejoin="round" vectorEffect="non-scaling-stroke" points={points} />
              </g>;
            })}
          </svg>
          {parts.filter(part => part.length === 1).map(([p], i) => <i key={i} style={{ left: x(p.time) + "%", bottom: position(p.value) + "%" }} />)}
          {value !== null && <i className="chart-point" style={{ left: x(current.time) + "%", bottom: position(value) + "%" }} />}
        </div>;
      })}
      {cursor !== undefined && <div className="chart-cursor" style={{ left: x(current.time) + "%" }} />}
      <div className="chart-times">{ticks.map((tick, i) =>
        <span key={i} style={{ left: i * 100 / (tickCount - 1) + "%" }}>{span > 2 * 86400000 ? tick.slice(0, 5) : tick.slice(-5)}</span>)}</div>
    </div>}
  </div>;
}
