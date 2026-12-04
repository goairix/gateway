import React, { useCallback, useEffect, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { Icon, Search, Metrics, Chart, Loads, fmt } from './widgets'
import { trafficWindow, serviceInventory, instancePolicy, routeRole } from './telemetry'
import Services, { ServiceImpact } from './services'
import RouteTrial from './route-trial'
import HistoryDetails from './history-details'
import './style.css'

async function api(path, body) {
  const response = await fetch('/api/' + path, {
    cache: 'no-store',
    ...(body && {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify(body),
    }),
  })
  const data = await response.json().catch(() => null)
  if (!response.ok) throw new Error(data?.error || '请求失败（HTTP ' + response.status + '）')
  if (!data) throw new Error('网关返回了无效响应')
  return data
}

function time(value) {
  if (!value || String(value).startsWith('0001-')) return '—'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString('zh-CN', { hour12: false })
}

function auth(value) {
  if (value === false || !value) return '未启用'
  return value === true ? '已启用' : value
}

function GlobalPrefix({ value }) {
  return (
    <span>
      全局路径前缀 <code>{value == null ? '未上报' : value || '无'}</code>
    </span>
  )
}

function RouteTable({ routes, change }) {
  if (!routes?.length) return <p className="empty">暂无路由配置</p>
  return (
    <div className="scroll">
      <table>
        <thead>
          <tr>
            <th>路由名称</th>
            <th>路由前缀</th>
            <th>目标服务</th>
            <th>超时</th>
            <th>鉴权</th>
            {change && <th>操作</th>}
          </tr>
        </thead>
        <tbody>
          {routes.map((route) => (
            <tr key={route.name}>
              <td className="strong">{route.name}</td>
              <td>
                <code>{route.prefix}</code>
              </td>
              <td>
                {route.service}
                {route.canary_services == null && <small className="protocol">灰度候选未上报</small>}
                {route.canary_services?.length > 0 && (
                  <small className="protocol">灰度候选 · {route.canary_services.join('、')}</small>
                )}
                {route.type && <small className="protocol">{route.type.toUpperCase()}</small>}
              </td>
              <td>
                <code>{route.timeout || '—'}</code>
              </td>
              <td>{auth(route.auth)}</td>
              {change && (
                <td>
                  <div className="actions">
                    <button className="link" onClick={() => change('update', route)}>
                      编辑
                    </button>
                    <button className="link danger" onClick={() => change('delete', route)}>
                      删除
                    </button>
                  </div>
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

const states = { applied: '已生效', pending: '待同步', unreachable: '不可达', unknown: '配置待确认' }
function Nodes({ nodes }) {
  if (!nodes.length) return <p className="empty">暂无可观测节点</p>
  return nodes.map((node) => (
    <details className="node" key={node.name}>
      <summary>
        <strong>{node.name}</strong>
        <span className={'pill ' + node.state}>{states[node.state] || node.state}</span>
        <span className="sub">
          {node.diagnostic ||
            (node.state === 'pending'
              ? node.differences?.[0] || '配置摘要不同'
              : '生效时间 ' + time(node.applied_at))}
        </span>
      </summary>
      <div className="nodebody">
        {node.differences?.length > 0 && (
          <>
            <h3>待同步的配置</h3>
            <ul>
              {node.differences.map((item, i) => (
                <li key={i}>{item}</li>
              ))}
            </ul>
          </>
        )}
        {node.state !== 'unreachable' && (
          <>
            <div className="nodemetrics">
              <span>
                进程堆内存{' '}
                <b>
                  {Number.isFinite(node.runtime?.heap_bytes)
                    ? fmt(node.runtime.heap_bytes / 1048576) + ' MiB'
                    : '未知'}
                </b>
              </span>
              <span>
                Goroutines <b>{fmt(node.runtime?.goroutines)}</b>
              </span>
              <span>
                处理中请求 <b>{fmt(node.traffic?.active)}</b>
              </span>
              <span>
                采集累计完成 <b>{fmt(node.traffic?.total)}</b>
              </span>
              <span>
                采集累计 5xx <b>{fmt(node.traffic?.errors)}</b>
              </span>
              <span>
                采集起始时间{' '}
                <b>{node.traffic_enabled === false ? '采集已关闭' : time(node.traffic?.started_at)}</b>
              </span>
            </div>
            <GlobalPrefix value={node.route_prefix} />
            <p>
              生效摘要 <code>{node.digest || '—'}</code>
            </p>
            <h3>节点已应用的服务控制</h3>
            {node.service_controls == null ? (
              <p>未上报</p>
            ) : !node.service_controls.length ? (
              <p>无覆盖</p>
            ) : (
              node.service_controls.map((c) => (
                <p key={c.service}>
                  <b>{c.service}</b> · {c.paused ? '暂停服务' : '允许流量'}{' '}
                  {(c.instances || []).map((i) => (
                    <span key={i.id}>
                      {' '}
                      · {i.id}（{instancePolicy(c.paused, i)}，权重 {i.weight ?? '跟随发现'}）
                    </span>
                  ))}
                </p>
              ))
            )}
            <h3>节点实际路由</h3>
            {node.routes ? <RouteTable routes={node.routes} /> : <p className="empty">节点路由未上报</p>}
          </>
        )}
      </div>
    </details>
  ))
}

function History({ history, rollback }) {
  if (!history.length) return <p className="empty">暂无配置变更记录</p>
  return (
    <div className="scroll">
      <table>
        <thead>
          <tr>
            <th>时间</th>
            <th>操作</th>
            <th>操作人</th>
            <th>原因</th>
            <th>变更详情</th>
            {rollback && <th>恢复</th>}
          </tr>
        </thead>
        <tbody>
          {history.map((item) => (
            <tr key={item.id}>
              <td>{time(item.time)}</td>
              <td>{actions[item.action] || item.action}</td>
              <td>{item.actor}</td>
              <td>{item.reason}</td>
              <td>
                <HistoryDetails record={item} />
              </td>
              {rollback && (
                <td>
                  <button className="link" onClick={() => rollback(item)}>
                    {item.scope === 'change' ? '撤销本次变更' : '整段恢复'}
                  </button>
                </td>
              )}
            </tr>
          ))}
        </tbody>
      </table>
    </div>
  )
}

const emptyRoute = {
  name: '',
  prefix: '',
  service: '',
  type: 'http',
  timeout: '5s',
  load_balancer: 'round_robin',
  strip_prefix: false,
  auth_scheme: '',
  auth_mode: 'required',
}
const actions = {
  publish: '发布',
  create: '新增',
  update: '编辑',
  delete: '删除',
  rollback: '回滚',
  service_pause: '暂停服务',
  service_resume: '恢复服务',
  instance_offline: '摘流实例',
  instance_online: '恢复实例流量',
  instance_weight: '调整实例权重',
}

function formValues(route) {
  return Object.fromEntries(
    Object.entries(emptyRoute).map(([key, fallback]) => [key, route?.[key] || fallback]),
  )
}

function changeBody(draft, fields, reason, weight) {
  const body = { version: draft.version, reason: reason.trim() }
  if (draft.record) return { ...body, rollback_id: draft.record.id }
  body.operation = draft.operation
  if (draft.control) {
    body.service = draft.service
    if (draft.instanceID) body.instance_id = draft.instanceID
    if (draft.operation === 'instance_weight') body.weight = weight === '' ? null : Number(weight)
    return body
  }
  if (draft.route) body.route = draft.route.name
  if (draft.operation === 'delete') return body
  const original = formValues(draft.route)
  body.fields = {}
  for (const [key, value] of Object.entries(fields)) {
    if (key === 'auth_mode' && !fields.auth_scheme) continue
    const normalized = typeof value === 'string' ? value.trim() : value
    const enablingAuth = key === 'auth_mode' && !original.auth_scheme && fields.auth_scheme
    if (!draft.route || normalized !== original[key] || enablingAuth) body.fields[key] = normalized
  }
  return body
}

function RouteFields({ values, setValues, schemes, globalPrefix }) {
  function field(key) {
    return { value: values[key], onChange: (e) => setValues({ ...values, [key]: e.target.value }) }
  }
  return (
    <div className="fieldgrid">
      <label>
        路由名称
        <input autoFocus required {...field('name')} />
      </label>
      <label>
        路由前缀
        <input required placeholder="/users" {...field('prefix')} />
      </label>
      <label>
        目标服务
        <input required {...field('service')} />
      </label>
      <label>
        协议
        <select {...field('type')}>
          {['http', 'websocket', 'sse'].map((v) => (
            <option key={v} value={v}>
              {v.toUpperCase()}
            </option>
          ))}
        </select>
      </label>
      <label>
        请求超时
        <input required placeholder="例如 5s" {...field('timeout')} />
      </label>
      <label>
        负载均衡
        <select {...field('load_balancer')}>
          {['round_robin', 'weighted', 'random', 'ip_hash', 'least_conn'].map((v) => (
            <option key={v}>{v}</option>
          ))}
        </select>
      </label>
      <label>
        鉴权方案
        <select {...field('auth_scheme')}>
          <option value="">不启用鉴权</option>
          {schemes.map((v) => (
            <option key={v}>{v}</option>
          ))}
        </select>
      </label>
      <label>
        默认鉴权模式
        <select disabled={!values.auth_scheme} {...field('auth_mode')}>
          <option value="required">必须鉴权</option>
          <option value="optional">可选鉴权</option>
          <option value="none">跳过鉴权</option>
        </select>
      </label>
      <label className="checkbox">
        <input
          type="checkbox"
          checked={values.strip_prefix}
          onChange={(e) => setValues({ ...values, strip_prefix: e.target.checked })}
        />
        转发时移除路由前缀
      </label>
      <div className="path-example">
        <GlobalPrefix value={globalPrefix} />
        （只读）
      </div>
    </div>
  )
}

function ChangeDialog({ draft, state, close, saved, refreshError }) {
  const dialog = useRef(null)
  const [fields, setFields] = useState(() => formValues(draft.route || { service: draft.service }))
  const [reason, setReason] = useState('')
  const [weight, setWeight] = useState(draft.weight ?? '')
  const [preview, setPreview] = useState(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const stale = state.version !== draft.version || state.mode !== 'etcd' || state.writable === false
  const rollback = Boolean(draft.record)
  const operation = rollback ? '回滚' : actions[draft.operation]
  const hasFields = ['create', 'update'].includes(draft.operation)
  const body = changeBody(draft, fields, reason, weight)
  const validChange = !hasFields || Object.keys(body.fields).length > 0
  useEffect(() => {
    const el = dialog.current
    el.showModal()
    return () => el.close()
  }, [])
  async function submit(event) {
    event.preventDefault()
    if (stale || busy) return
    setBusy(true)
    setError('')
    try {
      if (preview === null) {
        const data = await api('preview', body)
        setPreview(data.changes || [])
      } else {
        await api(rollback ? 'rollback' : 'publish', body)
        saved(draft.control || rollback ? '配置已更新' : '路由已' + operation)
      }
    } catch (err) {
      setError(err.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <dialog
      ref={dialog}
      aria-labelledby="dialog-title"
      onCancel={(event) => {
        event.preventDefault()
        if (!busy) close()
      }}
    >
      <form onSubmit={submit}>
        <h2 id="dialog-title">
          {(preview ? '确认' : '') + operation + (draft.control ? '' : rollback ? '配置' : '路由')}
        </h2>
        {rollback && (
          <p className="sub">
            {draft.record.scope === 'change'
              ? `将撤销 ${time(draft.record.time)} 对「${draft.record.target}」的变更。后续修改过的字段会在预览时提示冲突。`
              : '旧版快照将恢复整个路由或服务控制配置段，覆盖该段后续修改。请逐项核对预览。'}
          </p>
        )}
        {draft.route && (
          <p className={draft.operation === 'delete' ? 'delete-target' : 'sub'}>
            {draft.route.name} · <code>{draft.route.prefix}</code>
          </p>
        )}
        {draft.control && (
          <p className="sub">
            {draft.service}
            {draft.instanceID && ' · ' + draft.instanceID}
          </p>
        )}
        <fieldset disabled={busy || preview !== null}>
          {draft.operation === 'instance_weight' && (
            <label>
              覆盖权重
              <input
                type="number"
                min="0"
                step="1"
                placeholder="留空以使用服务发现权重"
                value={weight}
                onChange={(e) => setWeight(e.target.value)}
              />
              <small>权重为 0 时停止向该实例分流；正权重参与加权负载均衡。留空恢复发现权重。</small>
            </label>
          )}
          {draft.operation === 'instance_online' && (
            <p className="path-example">恢复流量后，实例仍需满足服务发现的可用条件。</p>
          )}
          {hasFields && (
            <RouteFields
              values={fields}
              setValues={setFields}
              globalPrefix={state.route_prefix}
              schemes={state.auth_schemes || []}
            />
          )}
          <label>
            {operation}原因
            <textarea required rows="2" value={reason} onChange={(e) => setReason(e.target.value)} />
          </label>
        </fieldset>
        {(hasFields || draft.operation === 'delete') && (
          <RouteTrial
            api={api}
            version={draft.version}
            preview={preview !== null}
            disabled={stale || busy}
            mode={state.mode}
            environment={state.environment}
            writable={state.writable}
            initialPath={(state.route_prefix || '') + (draft.route?.prefix || '/')}
            draft={
              validChange ? { operation: body.operation, route: body.route, fields: body.fields } : undefined
            }
          />
        )}
        {preview !== null && (
          <section className="diff">
            <h3>变更预览</h3>
            {preview.length ? (
              <ul>
                {preview.map((line, i) => (
                  <li key={i}>{line}</li>
                ))}
              </ul>
            ) : (
              <p>无配置差异</p>
            )}
          </section>
        )}
        {preview !== null && draft.control && !stale && (
          <ServiceImpact state={state} change={body} refreshError={refreshError} />
        )}
        {stale && (
          <p role="alert" className="error">
            配置已更新，请关闭窗口并基于最新版本重新预览。
          </p>
        )}
        {error && (
          <p role="alert" className="error">
            {error}
          </p>
        )}
        <footer>
          <button type="button" disabled={busy} onClick={close}>
            取消
          </button>
          {preview !== null && (
            <button
              type="button"
              disabled={busy}
              onClick={() => {
                setPreview(null)
                setError('')
              }}
            >
              返回编辑
            </button>
          )}
          <button
            className={draft.operation === 'delete' ? 'destructive' : 'primary'}
            disabled={busy || stale || !reason.trim() || !validChange || preview?.length === 0}
          >
            {busy ? '处理中…' : preview !== null ? '确认' + operation : '预览变更'}
          </button>
        </footer>
      </form>
    </dialog>
  )
}

const pages = {
  overview: '总览',
  routes: '路由管理',
  services: '服务管理',
  nodes: '节点状态',
  traffic: '流量监控',
  history: '发布记录',
}

function locationView() {
  const [page, query] = window.location.hash.slice(1).split('?')
  return {
    page: Object.hasOwn(pages, page) ? page : 'overview',
    service: new URLSearchParams(query).get('service') || '',
  }
}

function RoutePage({ routes, selected, change, version, globalPrefix, mode, environment }) {
  const [search, setSearch] = useState(''),
    [protocol, setProtocol] = useState('')
  const list = routes.filter(
    (r) =>
      (!selected || routeRole(r, selected)) &&
      (!protocol || (r.type || 'http') === protocol) &&
      [r.name, r.prefix, r.service, ...(r.canary_services || [])].some((v) =>
        v.toLowerCase().includes(search.trim().toLowerCase()),
      ),
  )
  return (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="routes" />
          路由列表 <small>{routes.length}</small>
        </h2>
        {change && (
          <button className="primary" onClick={() => change('create', null, selected)}>
            <Icon name="add" size={15} />
            新增路由
          </button>
        )}
      </div>
      <div className="filters">
        <Search label="搜索路由、路径或服务" value={search} set={setSearch} />
        <select aria-label="筛选协议" value={protocol} onChange={(e) => setProtocol(e.target.value)}>
          <option value="">全部协议</option>
          {['http', 'websocket', 'sse'].map((p) => (
            <option value={p} key={p}>
              {p.toUpperCase()}
            </option>
          ))}
        </select>
        {selected && (
          <a className="filterchip" href="#routes">
            服务 {selected} ×
          </a>
        )}
      </div>
      {list.length || !routes.length ? (
        <RouteTable routes={list} change={change} />
      ) : (
        <p className="empty">没有匹配的路由</p>
      )}
      <RouteTrial
        api={api}
        mode={mode}
        environment={environment}
        writable={!!change}
        version={version}
        initialPath={(globalPrefix || '') + (list[0]?.prefix || '/')}
      />
    </section>
  )
}

function ConfigInfo({ state }) {
  const fields = [
    ['环境', state.environment],
    ['配置来源', state.mode === 'etcd' ? 'etcd' : '静态 YAML'],
    ['全局路径前缀', state.configuration_error ? '未知' : (state.route_prefix ?? '未上报')],
    ['配置版本', state.version],
    ['摘要', state.digest],
  ]
  return (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="shield" />
          配置快照
        </h2>
      </div>
      <dl className="snapshot">
        {fields.map(([k, v]) => (
          <div key={k}>
            <dt>{k}</dt>
            <dd>{v || (k === '全局路径前缀' ? '无' : '—')}</dd>
          </div>
        ))}
      </dl>
    </section>
  )
}

function HistoryPage({ history, rollback }) {
  const [search, setSearch] = useState('')
  const items = history.filter((h) =>
    [h.actor, h.reason, h.id, h.target, actions[h.action] || h.action].some((v) =>
      v?.toLowerCase().includes(search.trim().toLowerCase()),
    ),
  )
  return (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="history" />
          变更记录 <small>{history.length}</small>
        </h2>
      </div>
      <div className="filters">
        <Search value={search} set={setSearch} label="搜索对象、操作人、原因或操作" />
      </div>
      {items.length || !search ? (
        <History history={items} rollback={rollback} />
      ) : (
        <p className="empty">没有匹配的发布记录</p>
      )}
    </section>
  )
}

function NodePage({ nodes }) {
  const [filter, setFilter] = useState('')
  return (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="nodes" />
          网关节点 <small>{nodes.length}</small>
        </h2>
        <select aria-label="筛选节点状态" value={filter} onChange={(e) => setFilter(e.target.value)}>
          <option value="">全部状态</option>
          {Object.entries(states).map(([state, label]) => (
            <option key={state} value={state}>
              {label}
            </option>
          ))}
        </select>
      </div>
      <Nodes nodes={nodes.filter((n) => !filter || n.state === filter)} />
    </section>
  )
}

function App() {
  const [state, setState] = useState(null)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [updated, setUpdated] = useState('')
  const [view, setView] = useState(locationView)
  const [minutes, setMinutes] = useState(5)
  const [received, setReceived] = useState(Date.now)
  useEffect(() => {
    function navigate() {
      setView(locationView())
      setNotice('')
      setDraft(null)
      window.scrollTo(0, 0)
    }
    window.addEventListener('hashchange', navigate)
    return () => window.removeEventListener('hashchange', navigate)
  }, [])
  const [draft, setDraft] = useState(null)
  const latest = useRef(0)
  const refresh = useCallback(async () => {
    const sequence = ++latest.current
    try {
      const data = await api('state')
      if (latest.current !== sequence) return
      setState(data)
      setReceived(Date.now())
      setUpdated(new Date().toLocaleTimeString('zh-CN', { hour12: false }))
      setError('')
    } catch (err) {
      if (sequence === latest.current) setError(err.message)
    }
  }, [])
  useEffect(() => {
    let stopped = false,
      timer
    async function poll() {
      await refresh()
      if (!stopped) timer = window.setTimeout(poll, 5000)
    }
    poll()
    return () => {
      stopped = true
      clearTimeout(timer)
      latest.current++
    }
  }, [refresh])
  const routes = state?.routes || [],
    nodes = state?.nodes || [],
    history = state?.history || []
  const writable = state?.mode === 'etcd' && state.writable !== false
  function startChange(operation, route, service) {
    setNotice('')
    setDraft({ operation, route, service, version: state.version })
  }
  const { page } = view
  const data = trafficWindow(nodes, minutes, received)
  const inventory = serviceInventory(routes, nodes, state?.service_controls)
  const configError = state?.configuration_error
  const chart = <Chart data={data} nodes={nodes} minutes={minutes} setMinutes={setMinutes} />
  const metrics = <Metrics data={data} nodes={nodes} configError={configError} />
  return (
    <div className="shell">
      <aside>
        <a className="brand" href="#overview">
          <i>
            <Icon name="brand" size={23} />
          </i>
          <b>网关运维台</b>
        </a>
        <nav aria-label="主导航">
          {Object.entries(pages).map(([id, title]) => (
            <a href={'#' + id} key={id} aria-current={page === id ? 'page' : undefined}>
              <Icon name={id} />
              {title}
            </a>
          ))}
        </nav>
        {state && (
          <div className="railfoot">
            <Icon name="shield" />
            <span>{writable ? '运维账号 · 可发布' : '当前只读'}</span>
          </div>
        )}
      </aside>
      <div className="workspace">
        <header className="topbar">
          <div>
            <Icon name="grid" size={16} />
            运维工作区 <span>/</span>
            <b>{pages[page]}</b>
          </div>
          {state && (
            <span className="envtag">
              <i />
              {state.environment || '默认环境'}
            </span>
          )}
        </header>
        <main>
          <div className="pagehead">
            <div>
              <h1>{page === 'overview' ? '网关总览' : pages[page]}</h1>
              <p className="sub">
                {updated ? '上次成功刷新 ' + updated + ' · 每 5 秒轮询' : '正在读取网关状态'}
              </p>
            </div>
            <button onClick={refresh}>
              <Icon name="refresh" size={15} />
              刷新状态
            </button>
          </div>
          {error && (
            <div role="alert" className="error">
              刷新失败 · {error}
              {state && '。当前显示上次成功读取的数据。'}
            </div>
          )}
          {configError && (
            <div role="alert" className="error">
              配置源不可用 · {configError}
            </div>
          )}
          {notice && (
            <div role="status" className="notice">
              {notice}
            </div>
          )}
          {state && (
            <>
              {page === 'overview' && (
                <>
                  <Metrics
                    data={data}
                    nodes={nodes}
                    configError={configError}
                    overview={{ routes, inventory }}
                  />
                  <div className="dashboardgrid">
                    {chart}
                    <Loads data={data} />
                  </div>
                  <div className="dashboardgrid">
                    <section className="card">
                      <div className="cardhead">
                        <h2>
                          <Icon name="history" />
                          最近发布
                        </h2>
                        <a href="#history">
                          全部记录 <Icon name="arrow" size={14} />
                        </a>
                      </div>
                      {configError ? (
                        <p className="empty">发布记录暂不可用</p>
                      ) : (
                        <History history={history.slice(0, 4)} />
                      )}
                    </section>
                    <ConfigInfo state={state} />
                  </div>
                </>
              )}
              {page === 'routes' && (
                <>
                  {configError ? (
                    <p className="card empty">配置恢复后可查看路由</p>
                  ) : (
                    <RoutePage
                      key={view.service}
                      mode={state.mode}
                      environment={state.environment}
                      version={state.version}
                      globalPrefix={state.route_prefix}
                      routes={routes}
                      selected={view.service}
                      change={writable && startChange}
                    />
                  )}
                  <ConfigInfo state={state} />
                </>
              )}
              {page === 'services' && (
                <Services
                  inventory={inventory}
                  nodes={nodes}
                  canWrite={writable}
                  configError={configError}
                  control={(operation, service, instanceID, weight) => {
                    setNotice('')
                    setDraft({
                      operation,
                      service,
                      instanceID,
                      weight,
                      control: true,
                      version: state.version,
                    })
                  }}
                  create={(name) => startChange('create', null, name)}
                  openRoutes={(name) => {
                    window.location.hash = 'routes?service=' + encodeURIComponent(name)
                  }}
                />
              )}
              {page === 'nodes' && <NodePage nodes={nodes} />}
              {page === 'traffic' && (
                <>
                  {metrics}
                  {chart}
                  <Loads data={data} />
                  <section className="card">
                    <div className="cardhead">
                      <h2>
                        <Icon name="nodes" />
                        节点流量明细
                      </h2>
                      <span className="caption">
                        窗口内上报 {data.reporters}/{nodes.length}
                      </span>
                    </div>
                    <div className="scroll">
                      <table>
                        <thead>
                          <tr>
                            <th>网关节点</th>
                            <th>窗口请求数</th>
                            <th>处理中</th>
                            <th>累计完成</th>
                            <th>累计 5xx</th>
                            <th>样本覆盖</th>
                          </tr>
                        </thead>
                        <tbody>
                          {data.loads.map((n) => (
                            <tr key={n.name}>
                              <td>{n.name}</td>
                              <td>{n.count ? fmt(n.requests) : '—'}</td>
                              <td>{fmt(n.active)}</td>
                              <td>{fmt(n.total)}</td>
                              <td>{fmt(n.errors)}</td>
                              <td>{n.disabled ? '采集已关闭' : n.count + '/' + data.slots.length}</td>
                            </tr>
                          ))}
                        </tbody>
                      </table>
                    </div>
                  </section>
                </>
              )}
              {page === 'history' &&
                (configError ? (
                  <p className="card empty">配置恢复后可查看发布记录</p>
                ) : (
                  <HistoryPage
                    history={history}
                    rollback={writable && ((record) => setDraft({ record, version: state.version }))}
                  />
                ))}
              {draft && (
                <ChangeDialog
                  draft={draft}
                  refreshError={error}
                  state={state}
                  close={() => setDraft(null)}
                  saved={(op) => {
                    setDraft(null)
                    setNotice(op + '，可在节点状态中查看生效进度。')
                    refresh()
                  }}
                />
              )}
            </>
          )}
        </main>
      </div>
    </div>
  )
}

createRoot(document.getElementById('root')).render(<App />)
