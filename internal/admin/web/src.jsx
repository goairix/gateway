import React, { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { FilterChoices, Icon, Search, Metrics, Chart, Loads, fmt } from './widgets'
import { trafficWindow, serviceInventory, instancePolicy, routeRole } from './telemetry'
import { Access, Login } from './access'
import Services, { ServiceImpact } from './services'
import RouteTrial from './route-trial'
import HistoryDetails from './history-details'
import './style.css'

async function api(path, body) {
  const response = await fetch('/api/' + path, {
    cache: 'no-store',
    headers: { 'X-Gateway-Console': '1', ...(body && { 'Content-Type': 'application/json' }) },
    ...(body && {
      method: 'POST',
      body: JSON.stringify(body),
    }),
  })
  const data = await response.json().catch(() => null)
  if (response.status === 401 && !['login', 'session'].includes(path))
    window.dispatchEvent(new Event('session-ended'))
  if (!response.ok)
    throw Object.assign(new Error(data?.error || '请求失败（HTTP ' + response.status + '）'), {
      status: response.status,
    })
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
            <th>协议</th>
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
              <td>{route.type === 'websocket' ? 'WebSocket' : (route.type || 'http').toUpperCase()}</td>
              <td>
                {route.service}
                {route.canary_services == null && <small className="protocol">灰度候选未上报</small>}
                {route.canary_services?.length > 0 && (
                  <small className="protocol">灰度候选 · {route.canary_services.join('、')}</small>
                )}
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

function History({ history, rollback }) {
  const [expanded, setExpanded] = useState(null)
  if (!history.length) return <p className="empty">暂无配置变更记录</p>
  return (
    <div className="history-list">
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
            <Fragment key={item.id}>
              <tr className="record-row">
                <td className="record-time">{time(item.time)}</td>
                <td className="record-action">{actions[item.action] || item.action}</td>
                <td className="record-actor">{item.actor}</td>
                <td className="record-reason">{item.reason}</td>
                <td>
                  <button
                    type="button"
                    className="link record-toggle"
                    aria-expanded={expanded === item.id}
                    onClick={() => setExpanded(expanded === item.id ? null : item.id)}
                  >
                    <span aria-hidden="true">{expanded === item.id ? '▾' : '▸'}</span>
                    {item.target || '旧版快照'}
                  </button>
                </td>
                {rollback && (
                  <td>
                    <button className="link" onClick={() => rollback(item)}>
                      {item.scope === 'change' ? '撤销本次变更' : '整段恢复'}
                    </button>
                  </td>
                )}
              </tr>
              {expanded === item.id && (
                <tr className="record-detail">
                  <td colSpan={rollback ? 6 : 5}>
                    <HistoryDetails record={item} />
                  </td>
                </tr>
              )}
            </Fragment>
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
  const needed = draft.record ? 'config.rollback' : draft.control ? 'services.control' : 'routes.publish'
  const stale = state.version !== draft.version || !state.writable || !state.user.permissions.includes(needed)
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
        <div className="dialog-body">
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
              writable={state.writable && state.user.permissions.includes('cases.manage')}
              initialPath={(state.route_prefix || '') + (draft.route?.prefix || '/')}
              draft={
                validChange
                  ? { operation: body.operation, route: body.route, fields: body.fields }
                  : undefined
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
        </div>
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
  access: '账号与权限',
}

function locationView() {
  const [page, query] = window.location.hash.slice(1).split('?')
  return {
    page: Object.hasOwn(pages, page) ? page : 'overview',
    service: new URLSearchParams(query).get('service') || '',
    node: new URLSearchParams(query).get('node') || '',
  }
}

function RoutePage({ routes, selected, change, manageCases, version, globalPrefix, mode, environment }) {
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
    <>
      <section className="card">
        <div className="cardhead">
          <h2>
            <Icon name="routes" />
            路由列表 <small>{routes.length}</small>
          </h2>
          <span className="route-context caption">
            <GlobalPrefix value={globalPrefix} />
          </span>
          {change && (
            <button className="primary" onClick={() => change('create', null, selected)}>
              <Icon name="add" size={15} />
              新增路由
            </button>
          )}
        </div>
        <div className="filters">
          <Search label="搜索路由、路径或服务" value={search} set={setSearch} />
          <FilterChoices
            label="协议"
            value={protocol}
            set={setProtocol}
            options={{ '': '全部', http: 'HTTP', websocket: 'WebSocket', sse: 'SSE' }}
          />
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
      </section>
      <details className="card supplement">
        <summary>路由试算与回归</summary>
        <RouteTrial
          api={api}
          mode={mode}
          environment={environment}
          writable={manageCases}
          version={version}
          initialPath={(globalPrefix || '') + (list[0]?.prefix || '/')}
        />
      </details>
    </>
  )
}

function ConfigInfo({ state, collapsible = false }) {
  const fields = [
    ['环境', state.environment],
    ['配置来源', state.mode === 'etcd' ? 'etcd' : '静态 YAML'],
    ['全局路径前缀', state.configuration_error ? '未知' : (state.route_prefix ?? '未上报')],
    ['配置版本', state.version],
    ['摘要', state.digest],
  ]
  const fieldsList = (
    <dl className="snapshot">
      {fields.map(([k, v]) => (
        <div key={k}>
          <dt>{k}</dt>
          <dd>{v || (k === '全局路径前缀' ? '无' : '—')}</dd>
        </div>
      ))}
    </dl>
  )
  return collapsible ? (
    <details className="card supplement">
      <summary>配置快照</summary>
      {fieldsList}
    </details>
  ) : (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="shield" />
          配置快照
        </h2>
      </div>
      {fieldsList}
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

const nodeStates = { applied: '已生效', pending: '待同步', unknown: '待核对', unreachable: '无法核对' }

function NodeDetails({ node }) {
  const [section, setSection] = useState('routes')
  return (
    <section className="card node-detail">
      <div className="cardhead">
        <h2>
          <Icon name="nodes" />
          {node?.name || '节点不存在'}
        </h2>
        <a href="#nodes">返回节点列表</a>
      </div>
      {!node ? (
        <p className="empty">该节点已不在当前环境的节点列表中</p>
      ) : (
        <>
          <div className={'node-verdict ' + node.state}>
            <strong>
              {node.state === 'unreachable'
                ? '节点状态读取失败'
                : '配置' + (nodeStates[node.state] || '待核对')}
            </strong>
            {node.diagnostic && <p>{node.diagnostic}</p>}
            {node.state === 'applied' && <p>最近生效于 {time(node.applied_at)}</p>}
            {!!node.differences?.length && (
              <ul>
                {node.differences.map((d, i) => (
                  <li key={i}>{d}</li>
                ))}
              </ul>
            )}
          </div>
          {node.state !== 'unreachable' && (
            <>
              <div className="node-sections" role="group" aria-label="节点详情">
                {Object.entries({ routes: '生效路由', metrics: '运行指标', controls: '服务控制' }).map(
                  ([k, v]) => (
                    <button key={k} aria-pressed={k === section} onClick={() => setSection(k)}>
                      {v}
                    </button>
                  ),
                )}
              </div>
              {section === 'routes' && (
                <>
                  <div className="node-config">
                    <GlobalPrefix value={node.route_prefix} />
                    <details>
                      <summary>查看配置摘要</summary>
                      <code>{node.digest || '未上报'}</code>
                    </details>
                  </div>
                  {node.routes ? (
                    <RouteTable routes={node.routes} />
                  ) : (
                    <p className="empty">节点路由未上报</p>
                  )}
                </>
              )}
              {section === 'metrics' && (
                <div className="node-stats">
                  <section>
                    <h3>请求处理</h3>
                    {node.traffic_enabled === false || !node.traffic ? (
                      <p>{node.traffic_enabled === false ? '流量采集已关闭' : '流量指标未上报'}</p>
                    ) : (
                      <dl>
                        <div>
                          <dt>处理中请求</dt>
                          <dd>{fmt(node.traffic.active)}</dd>
                        </div>
                        <div>
                          <dt>累计完成</dt>
                          <dd>{fmt(node.traffic.total)}</dd>
                        </div>
                        <div>
                          <dt>累计 5xx</dt>
                          <dd>{fmt(node.traffic.errors)}</dd>
                        </div>
                        <div>
                          <dt>采集起始时间</dt>
                          <dd>{time(node.traffic.started_at)}</dd>
                        </div>
                      </dl>
                    )}
                  </section>
                  <section>
                    <h3>网关进程</h3>
                    <dl>
                      <div>
                        <dt>堆内存</dt>
                        <dd>
                          {Number.isFinite(node.runtime?.heap_bytes)
                            ? fmt(node.runtime.heap_bytes / 1048576) + ' MiB'
                            : '—'}
                        </dd>
                      </div>
                      <div>
                        <dt>Goroutines</dt>
                        <dd>{fmt(node.runtime?.goroutines)}</dd>
                      </div>
                    </dl>
                  </section>
                </div>
              )}
              {section === 'controls' &&
                (node.service_controls?.length ? (
                  <div className="scroll">
                    <table>
                      <thead>
                        <tr>
                          <th>服务</th>
                          <th>流量策略</th>
                          <th>实例覆盖</th>
                        </tr>
                      </thead>
                      <tbody>
                        {node.service_controls.map((c) => (
                          <tr key={c.service}>
                            <td>{c.service}</td>
                            <td>{c.paused ? '暂停服务' : '允许流量'}</td>
                            <td>
                              {c.instances?.length
                                ? c.instances.map((i) => (
                                    <div key={i.id}>
                                      {i.id} · {instancePolicy(c.paused, i)} · 权重 {i.weight ?? '跟随发现'}
                                    </div>
                                  ))
                                : '无'}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                ) : (
                  <p className="empty">
                    {node.service_controls == null ? '节点未上报服务控制' : '该节点没有服务控制覆盖'}
                  </p>
                ))}
            </>
          )}
        </>
      )}
    </section>
  )
}

function NodePage({ nodes, name }) {
  const [filter, setFilter] = useState('all')
  if (name) return <NodeDetails key={name} node={nodes.find((n) => n.name === name)} />
  const applied = nodes.filter((n) => n.state === 'applied')
  const attention = nodes.filter((n) => n.state !== 'applied')
  const filtered = { all: [...attention, ...applied], applied, attention }[filter]
  return (
    <>
      <div className="fleet-summary" role="group" aria-label="筛选网关节点">
        {[
          ['all', '全部节点', nodes.length, '本环境配置的网关', 'nodes'],
          ['applied', '配置已生效', applied.length, '与当前配置一致', 'shield'],
          ['attention', '需要排查', attention.length, '待同步或无法核对', 'errors'],
        ].map(([key, label, total, caption, icon]) => (
          <button key={key} aria-pressed={filter === key} onClick={() => setFilter(key)}>
            <Icon name={icon} />
            <span>{label}</span>
            <strong>{total}</strong>
            <small>{caption}</small>
          </button>
        ))}
      </div>
      <section className="card fleet">
        <div className="cardhead">
          <h2>
            <Icon name="nodes" />
            节点列表 <small>{filtered.length}</small>
          </h2>
        </div>
        {filtered.length ? (
          <table>
            <thead>
              <tr>
                <th>节点名称</th>
                <th>状态采集</th>
                <th>配置状态</th>
                <th>生效路由</th>
                <th>最近生效时间</th>
              </tr>
            </thead>
            <tbody>
              {filtered.map((n) => (
                <tr key={n.name}>
                  <td>
                    <a className="node-name" href={'#nodes?node=' + encodeURIComponent(n.name)}>
                      {n.name}
                      <Icon name="arrow" size={15} />
                    </a>
                  </td>
                  <td data-label="状态采集">
                    <span className={n.state === 'unreachable' ? 'read-failed' : ''}>
                      {n.state === 'unreachable' ? '读取失败' : '已上报'}
                    </span>
                  </td>
                  <td data-label="配置状态">
                    <span className={'pill ' + (n.state === 'unreachable' ? 'unknown' : n.state)}>
                      {nodeStates[n.state] || '待核对'}
                    </span>
                  </td>
                  <td data-label="生效路由">{n.routes?.length ?? '—'}</td>
                  <td data-label="最近生效时间">{time(n.applied_at)}</td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : (
          <p className="empty">
            {!nodes.length
              ? '本环境未配置网关节点'
              : filter === 'attention'
                ? '所有节点均已应用当前配置'
                : '暂无已确认生效的节点'}
          </p>
        )}
      </section>
    </>
  )
}

function App({ initialUser, signedOut }) {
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
  const user = state?.user || initialUser
  const can = (key) => user.permissions.includes(key)
  const writable = state?.mode === 'etcd' && state.writable
  const [leaving, setLeaving] = useState(false)
  async function logout() {
    setLeaving(true)
    try {
      await api('logout', {})
      signedOut()
    } catch (e) {
      setError(e.message)
      setLeaving(false)
    }
  }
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
          {Object.entries(pages)
            .filter(([id]) => id !== 'access' || can('access.manage'))
            .map(([id, title]) => (
              <a href={'#' + id} key={id} aria-current={page === id ? 'page' : undefined}>
                <Icon name={id} />
                {title}
              </a>
            ))}
        </nav>
        {state && (
          <div className="railfoot">
            <Icon name="shield" />
            <span>{state.mode === 'etcd' ? 'etcd 配置' : '静态配置 · 只读'}</span>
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
          <div className="account-bar">
            {state && (
              <span className="envtag">
                <i />
                {state.environment || '默认环境'}
              </span>
            )}
            <b>{user.name}</b>
            <span className="user-role">{user.role}</span>
            <button onClick={logout} disabled={leaving}>
              退出登录
            </button>
          </div>
        </header>
        <main>
          <div className="pagehead">
            <div>
              <h1>{page === 'overview' ? '网关总览' : pages[page]}</h1>
              {page !== 'access' && (
                <p className="sub">
                  {updated ? '上次成功刷新 ' + updated + ' · 每 5 秒轮询' : '正在读取网关状态'}
                </p>
              )}
            </div>
            {page !== 'access' && (
              <button onClick={refresh}>
                <Icon name="refresh" size={15} />
                刷新状态
              </button>
            )}
          </div>
          {error && (
            <div role="alert" className="error">
              刷新失败 · {error}
              {state && '。当前显示上次成功读取的数据。'}
            </div>
          )}
          {page === 'access' &&
            (can('access.manage') ? (
              <Access api={api} refreshUser={refresh} />
            ) : (
              <p className="card empty">当前账号无权管理账号与角色</p>
            ))}
          {configError && page !== 'access' && (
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
                      change={writable && can('routes.publish') && startChange}
                      manageCases={writable && can('cases.manage')}
                    />
                  )}
                  <ConfigInfo state={state} collapsible />
                </>
              )}
              {page === 'services' && (
                <Services
                  inventory={inventory}
                  nodes={nodes}
                  canWrite={writable && can('services.control')}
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
                  create={writable && can('routes.publish') && ((name) => startChange('create', null, name))}
                  openRoutes={(name) => {
                    window.location.hash = 'routes?service=' + encodeURIComponent(name)
                  }}
                />
              )}
              {page === 'nodes' && <NodePage nodes={nodes} name={view.node} />}
              {page === 'traffic' && (
                <>
                  {metrics}
                  <div className="dashboardgrid">
                    {chart}
                    <Loads data={data} />
                  </div>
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
                    rollback={
                      writable &&
                      can('config.rollback') &&
                      ((record) => setDraft({ record, version: state.version }))
                    }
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

function Session() {
  const channel = useRef(null)
  const [user, setUser] = useState(undefined)
  function changeUser(next) {
    setUser(next)
    channel.current?.postMessage('changed')
  }
  const [error, setError] = useState('')
  useEffect(() => {
    if (window.BroadcastChannel) {
      channel.current = new BroadcastChannel('gateway-admin-session')
      channel.current.onmessage = () => location.reload()
    }
    const ended = () => setUser(null)
    window.addEventListener('session-ended', ended)
    api('session')
      .then(setUser)
      .catch((e) => {
        if (e.status === 401) ended()
        else setError(e.message)
      })
    return () => {
      channel.current?.close()
      window.removeEventListener('session-ended', ended)
    }
  }, [])
  if (error)
    return (
      <div className="login-screen">
        <div className="card login-form">
          <p role="alert">{error}</p>
          <button onClick={() => location.reload()}>重试</button>
        </div>
      </div>
    )
  if (user === undefined) return <div className="login-screen">正在读取登录状态…</div>
  return user ? (
    <App key={user.name} initialUser={user} signedOut={() => changeUser(null)} />
  ) : (
    <Login api={api} signedIn={changeUser} />
  )
}
createRoot(document.getElementById('root')).render(<Session />)
