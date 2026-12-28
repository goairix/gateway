import React, { Fragment, useCallback, useEffect, useRef, useState } from 'react'
import { createRoot } from 'react-dom/client'
import { FilterChoices, Icon, Search, Metrics, Chart, Loads, fmt } from './widgets'
import { trafficWindow, serviceInventory, instancePolicy, routeRole } from './telemetry'
import { Login } from './login'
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

function governanceBadges(route) {
  const tags = []
  if (route.rate_limit_qps > 0) {
    const dim = route.rate_limit_key_by ? ` (${route.rate_limit_key_by})` : ''
    tags.push({ kind: 'limit', text: `限流 ${route.rate_limit_qps} QPS${dim}` })
  }
  if (route.max_concurrent > 0) {
    tags.push({ kind: 'bulkhead', text: `并发 ≤ ${route.max_concurrent}` })
  }
  if (route.retry_count > 0) {
    const conds = route.retry_conditions?.length ? ` (${route.retry_conditions.join(',')})` : ''
    tags.push({ kind: 'retry', text: `重试 ${route.retry_count}次${conds}` })
  }
  if (route.circuit_breaker_enabled) {
    tags.push({
      kind: 'cb',
      text: `熔断 ${route.circuit_breaker_threshold || 5}次/${route.circuit_breaker_timeout || '30s'}`,
    })
  }
  if (route.slow_start) {
    tags.push({ kind: 'retry', text: `慢启动 ${route.slow_start}` })
  }
  if (route.mirror_service && route.mirror_ratio > 0) {
    tags.push({
      kind: 'mirror',
      text: `镜像 ${route.mirror_service} (${Math.round(route.mirror_ratio * 100)}%)`,
    })
  }
  if (route.compression_enabled) {
    tags.push({ kind: 'cache', text: 'Gzip' })
  }
  if (route.cache_ttl) {
    tags.push({ kind: 'cache', text: `缓存 ${route.cache_ttl}` })
  }
  return tags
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
            <th>协议 / 负载</th>
            <th>目标服务</th>
            <th>超时</th>
            <th>鉴权</th>
            <th>治理策略</th>
            {change && <th>操作</th>}
          </tr>
        </thead>
        <tbody>
          {routes.map((route) => {
            const tags = governanceBadges(route)
            return (
              <tr key={route.name}>
                <td className="strong">{route.name}</td>
                <td>
                  <code>{route.prefix}</code>
                  {route.strip_prefix && <small className="protocol">剥离前缀</small>}
                  {route.hosts?.length > 0 && (
                    <small className="protocol">Host · {route.hosts.join(', ')}</small>
                  )}
                  {route.methods?.length > 0 && (
                    <small className="protocol">Method · {route.methods.join(', ')}</small>
                  )}
                </td>
                <td>
                  {route.type === 'websocket' ? 'WebSocket' : (route.type || 'http').toUpperCase()}
                  <small className="protocol">{route.load_balancer || 'round_robin'}</small>
                </td>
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
                <td>
                  {tags.length ? (
                    <div className="gov-pills">
                      {tags.map((t) => (
                        <span key={t.text} className={'gov-pill ' + t.kind}>
                          {t.text}
                        </span>
                      ))}
                    </div>
                  ) : (
                    <span className="muted">默认直通</span>
                  )}
                </td>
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
            )
          })}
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
  rate_limit_qps: '',
  retry_count: '',
  retry_conditions: ['5xx', 'timeout'],
  circuit_breaker_enabled: false,
  circuit_breaker_threshold: '5',
  circuit_breaker_timeout: '30s',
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
  return {
    name: route?.name || '',
    prefix: route?.prefix || '',
    service: route?.service || '',
    type: route?.type || 'http',
    timeout: route?.timeout || '5s',
    load_balancer: route?.load_balancer || 'round_robin',
    strip_prefix: Boolean(route?.strip_prefix),
    auth_scheme: route?.auth_scheme || '',
    auth_mode: route?.auth_mode || 'required',
    rate_limit_qps: route?.rate_limit_qps > 0 ? String(route.rate_limit_qps) : '',
    retry_count: route?.retry_count > 0 ? String(route.retry_count) : '',
    retry_conditions: route?.retry_conditions?.length ? [...route.retry_conditions] : ['5xx', 'timeout'],
    circuit_breaker_enabled: Boolean(route?.circuit_breaker_enabled),
    circuit_breaker_threshold: route?.circuit_breaker_threshold > 0 ? String(route.circuit_breaker_threshold) : '5',
    circuit_breaker_timeout: route?.circuit_breaker_timeout || '30s',
  }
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
  const basicKeys = ['name', 'prefix', 'service', 'type', 'timeout', 'load_balancer', 'strip_prefix', 'auth_scheme', 'auth_mode']
  for (const key of basicKeys) {
    const value = fields[key]
    if (key === 'auth_mode' && !fields.auth_scheme) continue
    const normalized = typeof value === 'string' ? value.trim() : value
    const enablingAuth = key === 'auth_mode' && !original.auth_scheme && fields.auth_scheme
    if (!draft.route || normalized !== original[key] || enablingAuth) body.fields[key] = normalized
  }

  const nextQPS = fields.rate_limit_qps === '' ? 0 : Number(fields.rate_limit_qps)
  const origQPS = original.rate_limit_qps === '' ? 0 : Number(original.rate_limit_qps)
  if ((!draft.route && nextQPS > 0) || (draft.route && nextQPS !== origQPS)) {
    body.fields.rate_limit_qps = nextQPS
  }

  const nextRetry = fields.retry_count === '' ? 0 : Number(fields.retry_count)
  const origRetry = original.retry_count === '' ? 0 : Number(original.retry_count)
  const condChanged = JSON.stringify(fields.retry_conditions) !== JSON.stringify(original.retry_conditions)
  if ((!draft.route && nextRetry > 0) || (draft.route && nextRetry !== origRetry)) {
    body.fields.retry_count = nextRetry
    if (nextRetry > 0) body.fields.retry_conditions = fields.retry_conditions
  } else if (draft.route && nextRetry > 0 && condChanged) {
    body.fields.retry_conditions = fields.retry_conditions
  }

  const cbOn = Boolean(fields.circuit_breaker_enabled)
  const origCbOn = Boolean(original.circuit_breaker_enabled)
  const nextThreshold = Number(fields.circuit_breaker_threshold || 5)
  const origThreshold = Number(original.circuit_breaker_threshold || 5)
  const nextCbTimeout = (fields.circuit_breaker_timeout || '30s').trim()
  const origCbTimeout = original.circuit_breaker_timeout
  if ((!draft.route && cbOn) || (draft.route && cbOn !== origCbOn)) {
    body.fields.circuit_breaker_enabled = cbOn
    if (cbOn) {
      body.fields.circuit_breaker_threshold = nextThreshold
      body.fields.circuit_breaker_timeout = nextCbTimeout
    }
  } else if (draft.route && cbOn && (nextThreshold !== origThreshold || nextCbTimeout !== origCbTimeout)) {
    body.fields.circuit_breaker_threshold = nextThreshold
    body.fields.circuit_breaker_timeout = nextCbTimeout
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
      <div className="gov-section">
        <strong>流量治理与容错（v1.0）</strong>
        <div className="fieldgrid">
          <label>
            路由限流 QPS
            <input
              type="number"
              min="0"
              step="1"
              placeholder="留空或 0 表示关闭"
              {...field('rate_limit_qps')}
            />
          </label>
          <label>
            幂等重试次数（0-10）
            <input
              type="number"
              min="0"
              max="10"
              step="1"
              placeholder="0 表示不重试"
              {...field('retry_count')}
            />
          </label>
          {Number(values.retry_count) > 0 && (
            <div className="retry-conds">
              <span>重试触发条件</span>
              <div className="cond-checks">
                {['5xx', 'timeout', 'connect_error'].map((cond) => (
                  <label key={cond} className="checkbox inline-check">
                    <input
                      type="checkbox"
                      checked={values.retry_conditions.includes(cond)}
                      onChange={(e) => {
                        const next = e.target.checked
                          ? [...values.retry_conditions, cond]
                          : values.retry_conditions.filter((c) => c !== cond)
                        setValues({ ...values, retry_conditions: next })
                      }}
                    />
                    {cond}
                  </label>
                ))}
              </div>
            </div>
          )}
          <label className="checkbox">
            <input
              type="checkbox"
              checked={values.circuit_breaker_enabled}
              onChange={(e) => setValues({ ...values, circuit_breaker_enabled: e.target.checked })}
            />
            启用实例级熔断器
          </label>
          {values.circuit_breaker_enabled && (
            <>
              <label>
                连续失败熔断阈值
                <input type="number" min="1" step="1" {...field('circuit_breaker_threshold')} />
              </label>
              <label>
                熔断恢复等待时长
                <input placeholder="例如 30s" {...field('circuit_breaker_timeout')} />
              </label>
            </>
          )}
        </div>
      </div>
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
  const stale = state.version !== draft.version || !state.writable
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
              writable={state.writable}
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
}

function locationView() {
  const [page, query] = window.location.hash.slice(1).split('?')
  return {
    page: Object.hasOwn(pages, page) ? page : 'overview',
    service: new URLSearchParams(query).get('service') || '',
    node: new URLSearchParams(query).get('node') || '',
  }
}

function RoutePage({ routes, selected, change, version, globalPrefix, mode, environment }) {
  const [search, setSearch] = useState(''),
    [protocol, setProtocol] = useState(''),
    [importOpen, setImportOpen] = useState(false),
    [importYAML, setImportYAML] = useState(''),
    [importResult, setImportResult] = useState(null),
    [importBusy, setImportBusy] = useState(false),
    [importError, setImportError] = useState(''),
    [exportBusy, setExportBusy] = useState(false),
    [exportError, setExportError] = useState('')
  const list = routes.filter(
    (r) =>
      (!selected || routeRole(r, selected)) &&
      (!protocol || (r.type || 'http') === protocol) &&
      [r.name, r.prefix, r.service, ...(r.canary_services || [])].some((v) =>
        v.toLowerCase().includes(search.trim().toLowerCase()),
      ),
  )

  async function runExportYAML() {
    setExportBusy(true)
    setExportError('')
    try {
      const response = await fetch('/api/config/export', {
        method: 'POST',
        cache: 'no-store',
        headers: { 'X-Gateway-Console': '1' },
      })
      if (response.status === 401) {
        window.dispatchEvent(new Event('session-ended'))
        return
      }
      if (!response.ok) {
        const data = await response.json().catch(() => null)
        throw new Error(data?.error || '导出配置失败（HTTP ' + response.status + '）')
      }
      const blob = await response.blob()
      const url = URL.createObjectURL(blob)
      try {
        const a = document.createElement('a')
        a.href = url
        a.download = 'gateway-routes.yaml'
        a.click()
      } finally {
        URL.revokeObjectURL(url)
      }
    } catch (e) {
      setExportError(e.message)
    } finally {
      setExportBusy(false)
    }
  }

  async function runImportPreview() {
    setImportBusy(true)
    setImportError('')
    setImportResult(null)
    try {
      const res = await api('config/import/preview', { yaml: importYAML })
      setImportResult(res)
    } catch (e) {
      setImportError(e.message)
    } finally {
      setImportBusy(false)
    }
  }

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
          <div className="actions">
            <button type="button" disabled={exportBusy} onClick={runExportYAML}>
              {exportBusy ? '导出中…' : '导出 YAML'}
            </button>
            <button type="button" onClick={() => setImportOpen((v) => !v)}>
              {importOpen ? '收起导入预览' : '导入 YAML 预览'}
            </button>
            {change && (
              <button className="primary" onClick={() => change('create', null, selected)}>
                <Icon name="add" size={15} />
                新增路由
              </button>
            )}
          </div>
        </div>
        {exportError && (
          <p className="error" role="alert">
            {exportError}
          </p>
        )}
        {importOpen && (
          <div className="import-box">
            <div className="import-head">
              <strong>YAML 配置校验与差异预览</strong>
              <label className="file-pick">
                读取本地 .yaml 文件
                <input
                  type="file"
                  accept=".yaml,.yml,text/yaml"
                  onChange={async (e) => {
                    const input = e.target
                    const file = input.files?.[0]
                    input.value = ''
                    if (!file) return
                    if (file.size > 256 * 1024) {
                      setImportError('YAML 文件超过 256 KiB 大小限制')
                      return
                    }
                    setImportYAML(await file.text())
                    setImportResult(null)
                    setImportError('')
                  }}
                />
              </label>
            </div>
            <textarea
              rows={7}
              placeholder={'粘贴路由 YAML（例如导出文件或 routes: [...] 片段），点击校验对比当前生效配置'}
              value={importYAML}
              onChange={(e) => {
                setImportYAML(e.target.value)
                setImportResult(null)
                setImportError('')
              }}
            />
            <div className="actions">
              <button
                type="button"
                className="primary"
                disabled={importBusy || !importYAML.trim()}
                onClick={runImportPreview}
              >
                {importBusy ? '校验中…' : '校验并对比差异'}
              </button>
            </div>
            {importError && (
              <p className="error" role="alert">
                {importError}
              </p>
            )}
            {importResult && (
              <div className="diff">
                {importResult.valid ? (
                  <>
                    <p>
                      <strong>校验通过</strong> · 共 {importResult.route_count} 条路由、
                      {importResult.control_count} 条服务控制
                    </p>
                    {!importResult.added_routes?.length &&
                    !importResult.modified_routes?.length &&
                    !importResult.removed_routes?.length &&
                    !importResult.control_changes?.length ? (
                      <p className="muted">与当前生效配置无差异</p>
                    ) : (
                      <ul>
                        {importResult.added_routes?.map((x) => (
                          <li key={'+' + x}>
                            <span className="gov-pill cache">新增</span> {x}
                          </li>
                        ))}
                        {importResult.modified_routes?.map((x) => (
                          <li key={'~' + x}>
                            <span className="gov-pill limit">变更</span> {x}
                          </li>
                        ))}
                        {importResult.removed_routes?.map((x) => (
                          <li key={'-' + x}>
                            <span className="gov-pill cb">移除</span> {x}
                          </li>
                        ))}
                        {importResult.control_changes?.map((x) => (
                          <li key={'c' + x}>
                            <span className="gov-pill retry">服务控制</span> {x}
                          </li>
                        ))}
                      </ul>
                    )}
                  </>
                ) : (
                  <p className="error" role="alert">
                    校验失败：{importResult.error}
                  </p>
                )}
              </div>
            )}
          </div>
        )}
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
          writable={!!change}
          version={version}
          initialPath={(globalPrefix || '') + (list[0]?.prefix || '/')}
        />
      </details>
    </>
  )
}

function formatBytes(n) {
  if (!n || n <= 0) return '不限制'
  if (n >= 1024 * 1024) return (n / (1024 * 1024)).toFixed(n % (1024 * 1024) === 0 ? 0 : 1) + ' MiB'
  if (n >= 1024) return (n / 1024).toFixed(0) + ' KiB'
  return n + ' B'
}

const discoveryLabels = {
  static: '静态配置',
  etcd: 'etcd 注册中心',
  consul: 'Consul 注册中心',
  nacos: 'Nacos 注册中心',
  k8s: 'Kubernetes EndpointSlice',
}

function ConfigInfo({ state, collapsible = false }) {
  const p = state.policies
  const fields = [
    ['环境', state.environment],
    ['配置来源', state.mode === 'etcd' ? 'etcd（可写）' : '静态 YAML（只读）'],
    ['服务发现', p?.discovery_type ? discoveryLabels[p.discovery_type] || p.discovery_type : '—'],
    ['全局路径前缀', state.configuration_error ? '未知' : (state.route_prefix ?? '未上报')],
    ['默认请求体上限', p ? formatBytes(p.max_request_body_size) : '—'],
    ['限流引擎', p ? `${p.rate_limit_algorithm || 'sliding_window'} · 上限 ${fmt(p.rate_limit_max_keys || 100000)} IP` : '—'],
    ['请求签名', p ? (p.request_sign_enabled ? `已启用 (${p.request_sign_algorithm || 'hmac-sha256'})` : '未启用') : '—'],
    ['CORS 允许来源', p ? (p.cors_origins?.length ? p.cors_origins.join(', ') : '未配置') : '—'],
    ['可信代理 CIDR', p ? (p.trusted_proxies_count > 0 ? `${p.trusted_proxies_count} 条` : '仅 RemoteAddr') : '—'],
    ['认证方案', p?.auth_scheme_details?.length ? p.auth_scheme_details.map((s) => `${s.name} (${s.type}${s.algorithms?.length ? '/' + s.algorithms.join(',') : ''})`).join('、') : '无'],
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
      <summary>配置与安全策略快照</summary>
      {fieldsList}
    </details>
  ) : (
    <section className="card">
      <div className="cardhead">
        <h2>
          <Icon name="shield" />
          配置与安全策略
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
                {Object.entries({
                  routes: '生效路由',
                  metrics: '运行指标',
                  controls: '服务控制',
                  breakers: `熔断器状态${node.circuit_breakers?.length ? ` (${node.circuit_breakers.length})` : ''}`,
                }).map(([k, v]) => (
                  <button key={k} aria-pressed={k === section} onClick={() => setSection(k)}>
                    {v}
                  </button>
                ))}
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
              {section === 'breakers' &&
                (node.circuit_breakers?.length ? (
                  <div className="scroll">
                    <table>
                      <thead>
                        <tr>
                          <th>服务</th>
                          <th>实例 ID</th>
                          <th>熔断器状态</th>
                          <th>失败计数 / 阈值</th>
                        </tr>
                      </thead>
                      <tbody>
                        {node.circuit_breakers.map((b) => (
                          <tr key={b.service + ':' + b.instance_id}>
                            <td className="strong">{b.service}</td>
                            <td>
                              <code>{b.instance_id}</code>
                            </td>
                            <td>
                              <span
                                className={
                                  'gov-pill ' +
                                  (b.state === 'open'
                                    ? 'cb'
                                    : b.state === 'half_open'
                                      ? 'limit'
                                      : 'cache')
                                }
                              >
                                {b.state === 'open'
                                  ? 'OPEN (已熔断)'
                                  : b.state === 'half_open'
                                    ? 'HALF-OPEN (探测中)'
                                    : 'CLOSED (正常)'}
                              </span>
                            </td>
                            <td>
                              {b.failures} / {b.threshold}
                            </td>
                          </tr>
                        ))}
                      </tbody>
                    </table>
                  </div>
                ) : (
                  <p className="empty">该节点暂无已触发或已初始化的实例级熔断器</p>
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
  const [autoRefresh, setAutoRefresh] = useState(true)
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
      if (!stopped && autoRefresh) timer = window.setTimeout(poll, 5000)
    }
    poll()
    return () => {
      stopped = true
      clearTimeout(timer)
      latest.current++
    }
  }, [refresh, autoRefresh])
  const routes = state?.routes || [],
    nodes = state?.nodes || [],
    history = state?.history || []
  const user = state?.user || initialUser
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
            <button onClick={logout} disabled={leaving}>
              退出登录
            </button>
          </div>
        </header>
        <main>
          <div className="pagehead">
            <div>
              <h1>{page === 'overview' ? '网关总览' : pages[page]}</h1>
              <p className="sub">
                {updated
                  ? '上次成功刷新 ' + updated + (autoRefresh ? ' · 每 5 秒轮询' : ' · 自动刷新已暂停')
                  : '正在读取网关状态'}
              </p>
            </div>
            <div className="pagehead-actions">
              <button onClick={() => setAutoRefresh((v) => !v)}>
                {autoRefresh ? '暂停轮询' : '恢复轮询'}
              </button>
              <button onClick={refresh}>
                <Icon name="refresh" size={15} />
                刷新状态
              </button>
            </div>
          </div>
          {error && (
            <div role="alert" className="error">
              刷新失败 · {error}
              {state && '。当前显示上次成功读取的数据。'}
            </div>
          )}
          {state?.node_discovery_error && <div role="alert" className="error">{state.node_discovery_error}</div>}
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
                  <ConfigInfo state={state} collapsible />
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
                  create={writable && ((name) => startChange('create', null, name))}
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
