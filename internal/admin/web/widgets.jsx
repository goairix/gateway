import React, { useEffect, useRef, useState } from 'react'

const paths = {
  access: "M16 21v-2a4 4 0 0 0-4-4H8a4 4 0 0 0-4 4v2 M14 7a4 4 0 1 1-8 0 4 4 0 0 1 8 0 M17 5a4 4 0 0 1 0 8 M20 21v-2a4 4 0 0 0-3-4",
  overview: 'M3 3h7v7H3z M14 3h7v7h-7z M3 14h7v7H3z M14 14h7v7h-7z',
  routes: 'M4 6h8a4 4 0 0 1 4 4v8 M12 15l4 4 4-4 M4 18h3a4 4 0 0 0 4-4V6',
  services: 'M3 7l9-5 9 5-9 5z M3 12l9 5 9-5 M3 17l9 5 9-5',
  nodes: 'M3 3h18v7H3z M3 14h18v7H3z M6 6.5h.1 M6 17.5h.1 M10 6.5h7 M10 17.5h7',
  traffic: 'M2 12h5l3-8 4 16 3-8h5',
  history: 'M3 10a9 9 0 1 1 1 7 M3 4v6h6 M12 7v5l4 2',
  refresh: 'M20 7a9 9 0 0 0-15-1L3 9m0-6v6h6 M4 17a9 9 0 0 0 15 1l2-3m0 6v-6h-6',
  search: 'M16 16l5 5 M18 10a8 8 0 1 1-16 0 8 8 0 0 1 16 0',
  arrow: 'M5 12h14m-6-6 6 6-6 6',
  add: 'M12 5v14M5 12h14',
  latency: 'M12 3a9 9 0 1 0 9 9 M12 7v5l4 2 M16 3h5v5',
  errors: 'M12 3l10 17H2z M12 9v4 M12 16h.01',
  grid: 'M4 5h6v6H4z M14 5h6v6h-6z M4 15h6v5H4z M14 15h6v5h-6z',
  brand: 'M3 7l9-5 9 5-9 5z M3 12l9 5 9-5 M3 17l9 5 9-5',
  shield: 'M12 2l8 4v6c0 5-4 8-8 10-4-2-8-5-8-10V6z M8 12l3 3 5-6',
}
export function Icon({ name, size = 18 }) {
  return (
    <svg
      aria-hidden="true"
      width={size}
      height={size}
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      strokeWidth="1.7"
      strokeLinecap="round"
      strokeLinejoin="round"
    >
      <path d={paths[name]} />
    </svg>
  )
}
export function Search({ value, set, label }) {
  return (
    <label className="search">
      <Icon name="search" size={16} />
      <input aria-label={label} placeholder={label} value={value} onChange={(e) => set(e.target.value)} />
    </label>
  )
}
export function FilterChoices({ label, value, set, options }) {
  return (
    <div className="choice-filter" role="group" aria-label={label}>
      <span>{label}</span>
      <div className="segment">
        {Object.entries(options).map(([key, name]) => (
          <button key={key} type="button" aria-pressed={value === key} onClick={() => set(key)}>
            {name}
          </button>
        ))}
      </div>
    </div>
  )
}
export const numbers = new Intl.NumberFormat('zh-CN', { maximumFractionDigits: 2 })
export function fmt(value) {
  return Number.isFinite(value) ? numbers.format(value) : '—'
}
export const series = {
  qps: { name: '请求速率', unit: 'req/s', color: '#396bf0', read: (s) => s.requests / 15 },
  latency: {
    name: '平均延迟',
    unit: 'ms',
    color: '#7965d9',
    read: (s) => (s.requests ? s.duration / s.requests : null),
  },
  errors: {
    name: '错误率',
    unit: '%',
    color: '#cc6339',
    read: (s) => (s.requests ? (s.errors * 100) / s.requests : null),
  },
}
function shortTime(ms, sec = false) {
  const date = new Date(ms)
  return date.toLocaleTimeString('zh-CN', {
    hour: '2-digit',
    minute: '2-digit',
    ...(sec && { second: '2-digit' }),
    hour12: false,
  })
}
export function Chart({ data, nodes, minutes, setMinutes }) {
  const [key, setKey] = useState('qps'),
    [hover, setHover] = useState(null)
  const svgRef = useRef(null)
  const [size, setSize] = useState({ width: 700, height: 200 })
  useEffect(() => {
    const observer = new ResizeObserver(([entry]) =>
      setSize({ width: entry.contentRect.width, height: entry.contentRect.height }),
    )
    observer.observe(svgRef.current)
    return () => observer.disconnect()
  }, [])
  const { width, height } = size
  const metric = series[key],
    left = 42,
    right = 18,
    top = 14,
    bottom = 28
  const points = data.slots.map((s) => (s.coverage ? metric.read(s) : null))
  const peak = Math.max(0, ...points.filter((v) => v !== null))
  const magnitude = 10 ** Math.floor(Math.log10(peak || 1)),
    max = Math.max(1, Math.ceil(peak / magnitude) * magnitude)
  const x = (i) => left + (i * (width - left - right)) / (points.length - 1)
  const y = (v) => height - bottom - (v * (height - bottom - top)) / max
  const groups = []
  points.forEach((v, i) => {
    if (v !== null) {
      if (i === 0 || points[i - 1] === null) groups.push([])
      groups.at(-1).push([x(i), y(v)])
    }
  })
  const focus = hover === null ? null : data.slots[hover]
  const marker = focus && points[hover] !== null
  function pointer(event) {
    const rect = event.currentTarget.getBoundingClientRect()
    const pos = ((event.clientX - rect.left) * width) / rect.width
    setHover(
      Math.max(
        0,
        Math.min(
          points.length - 1,
          Math.round(((pos - left) / (width - left - right)) * (points.length - 1)),
        ),
      ),
    )
  }
  return (
    <section className="card chart">
      <div className="cardhead">
        <h2>
          <Icon name="traffic" />
          流量趋势
        </h2>
        <div className="segment" aria-label="时间窗口">
          {[5, 15].map((m) => (
            <button
              key={m}
              aria-pressed={minutes === m}
              onClick={() => {
                setMinutes(m)
                setHover(null)
              }}
            >
              {m} 分钟
            </button>
          ))}
        </div>
      </div>
      <div className="series-tabs">
        {Object.entries(series).map(([id, s]) => (
          <button key={id} aria-pressed={key === id} onClick={() => setKey(id)}>
            {s.name}
          </button>
        ))}
      </div>
      <div className="plot">
        <span className="axis-unit">{metric.unit}</span>
        <svg
          ref={svgRef}
          role="img"
          aria-label={metric.name + '时间序列，方向键查看采样值'}
          viewBox={'0 0 ' + width + ' ' + height}
          preserveAspectRatio="none"
          tabIndex="0"
          onPointerMove={pointer}
          onPointerLeave={() => setHover(null)}
          onBlur={() => setHover(null)}
          onKeyDown={(e) => {
            if (['ArrowLeft', 'ArrowRight'].includes(e.key)) {
              e.preventDefault()
              setHover((i) =>
                Math.max(0, Math.min(points.length - 1, (i ?? -1) + (e.key === 'ArrowRight' ? 1 : -1))),
              )
            }
          }}
        >
          {Array.from({ length: 5 }, (_, i) => {
            const value = (i * max) / 4
            return (
              <g key={i}>
                <line className="gridline" x1={left} x2={width - right} y1={y(value)} y2={y(value)} />
                <text x={left - 8} y={y(value) + 4} textAnchor="end">
                  {fmt(value)}
                </text>
              </g>
            )
          })}
          {[0, 0.25, 0.5, 0.75, 1].map((v) => {
            const i = Math.round(v * (points.length - 1))
            return (
              <text
                key={v}
                x={x(i)}
                y={height - 8}
                textAnchor={v === 1 ? 'end' : v === 0 ? 'start' : 'middle'}
              >
                {shortTime(data.slots[i].start)}
              </text>
            )
          })}
          {groups.map((g, i) =>
            g.length === 1 ? (
              <circle key={i} cx={g[0][0]} cy={g[0][1]} r="3" fill={metric.color} />
            ) : (
              <g key={i}>
                <polygon
                  fill={metric.color}
                  opacity=".07"
                  points={[...g, [g.at(-1)[0], y(0)], [g[0][0], y(0)]].join(' ')}
                />
                <polyline
                  fill="none"
                  stroke={metric.color}
                  strokeWidth="2.5"
                  vectorEffect="non-scaling-stroke"
                  points={g.join(' ')}
                />
              </g>
            ),
          )}
          {focus && (
            <line x1={x(hover)} x2={x(hover)} y1={top} y2={y(0)} stroke="#8291ab" strokeDasharray="4 4" />
          )}
          {marker && <circle cx={x(hover)} cy={y(points[hover])} r="4" fill={metric.color} />}
        </svg>
        {!groups.length && (
          <span className="plotempty">
            {nodes.length > 0 && data.loads.every((n) => n.disabled) ? '所有节点已关闭流量采集' : data.observations ? '窗口内暂无有效指标值' : '暂无已上报的流量样本'}
          </span>
        )}
        {focus && (
          <output className="tooltip" style={{ [hover < points.length / 2 ? 'right' : 'left']: '8%' }}>
            {shortTime(focus.start, true)} · {fmt(points[hover])} {metric.unit}
            <br />
            上报节点 {focus.coverage}/{nodes.length}
          </output>
        )}
      </div>
      <div className="chartfoot">
        <span>15 秒采样 · 已完成窗口</span>
        <span>
          样本覆盖 {data.observations}/{data.expected}
        </span>
      </div>
    </section>
  )
}
export function Metrics({ data, nodes, configError, overview }) {
  const applied = nodes.filter((n) => n.state === 'applied').length
  function liveMetric(field) {
    const reports = data.loads.filter((n) => Number.isFinite(n[field]))
    return [
      reports.length ? fmt(reports.reduce((sum, n) => sum + n[field], 0)) : '—',
      reports.length + '/' + nodes.length + ' 节点上报',
    ]
  }
  const [active, activeCoverage] = liveMetric('active')
  const [total, totalCoverage] = liveMetric('total')
  const cards = overview
    ? [
        ['traffic', '在途请求', active, '次', '含 SSE / WS · ' + activeCoverage, 'blue', 'traffic'],
        ['history', '累计完成请求', total, '次', '本次采集以来 · ' + totalCoverage, 'violet', 'traffic'],
        [
          'routes',
          '配置路由',
          configError ? '—' : overview.routes.length,
          '条',
          '查看路由管理',
          'amber',
          'routes',
        ],
        [
          'services',
          '已知服务',
          overview.inventory.services.length || (overview.inventory.available ? '0' : '—'),
          '个',
          '服务发现 ' + overview.inventory.available + '/' + nodes.length + ' 节点上报',
          'green',
          'services',
        ],
      ]
    : [
        ['traffic', '请求速率', fmt(data.qps), 'req/s', '有样本时段均值', 'blue'],
        ['latency', '平均延迟', fmt(data.latency), 'ms', '按窗口请求数加权', 'violet'],
        ['errors', '错误率', fmt(data.errorRate), '%', '窗口内 5xx 请求占比', 'amber'],
        [
          'nodes',
          '已生效节点',
          nodes.length && !configError ? applied : '—',
          nodes.length ? '/ ' + nodes.length : '',
          '与当前配置一致',
          'green',
        ],
      ]
  return (
    <div className="kpis">
      {cards.map(([icon, label, value, unit, caption, color, page]) => (
        <section className={'kpi ' + color} key={icon}>
          <div>
            {page ? (
              <a href={'#' + page}>
                {label}
                <Icon name="arrow" size={13} />
              </a>
            ) : (
              <span>{label}</span>
            )}
            <i>
              <Icon name={icon} />
            </i>
          </div>
          <strong>
            {value}
            <small>{unit}</small>
          </strong>
          <p>{caption}</p>
        </section>
      ))}
    </div>
  )
}
export function Loads({ data }) {
  const total = data.requests
  return (
    <section className="card loadcard">
      <div className="cardhead">
        <h2>
          <Icon name="nodes" />
          节点负载分布
        </h2>
      </div>
      <div className="loadrows">
        {data.loads.map((n) => (
          <div key={n.name} className="loadrow">
            <div>
              <b>{n.name}</b>
              <span>{n.disabled ? '采集已关闭' : n.count ? fmt(n.requests) + ' 次' : '未上报'}</span>
            </div>
            <div className="track">
              <i style={{ width: (total ? (n.requests * 100) / total : 0) + '%' }} />
            </div>
          </div>
        ))}
        {!data.loads.length && <p className="empty">暂无已配置节点</p>}
      </div>
      <div className="chartfoot">按所选窗口内已上报的请求数统计</div>
    </section>
  )
}
