import React, {useCallback, useEffect, useRef, useState} from 'react'
import {createRoot} from 'react-dom/client'
import './style.css'

async function api(path, body) {
  const response = await fetch('/api/' + path, {
    cache: 'no-store',
    ...(body && {method: 'POST', headers: {'Content-Type': 'application/json'}, body: JSON.stringify(body)}),
  })
  const data = await response.json().catch(() => null)
  if (!response.ok) throw new Error(data?.error || '请求失败（HTTP ' + response.status + '）')
  if (!data) throw new Error('网关返回了无效响应')
  return data
}

function time(value) {
  if (!value || String(value).startsWith('0001-')) return '—'
  const date = new Date(value)
  return Number.isNaN(date.getTime()) ? value : date.toLocaleString('zh-CN', {hour12: false})
}

function auth(value) {
  if (value === false || !value) return '未启用'
  return value === true ? '已启用' : value
}

function RouteTable({routes, edit}) {
  if (!routes?.length) return <p className="empty">暂无路由配置</p>
  return <div className="scroll"><table>
    <thead><tr><th>路由名称</th><th>路径前缀</th><th>目标服务</th><th>超时</th><th>鉴权</th>{edit && <th>操作</th>}</tr></thead>
    <tbody>{routes.map(route => <tr key={route.name}>
      <td className="strong">{route.name}</td><td><code>{route.prefix}</code></td><td>{route.service}</td>
      <td><code>{route.timeout || '—'}</code></td><td>{auth(route.auth)}</td>
      {edit && <td><button className="link" onClick={() => edit(route)}>编辑超时</button></td>}
    </tr>)}</tbody>
  </table></div>
}

const states = {applied: '已生效', pending: '待同步', unreachable: '不可达'}
function Nodes({nodes}) {
  if (!nodes.length) return <p className="empty">暂无可观测节点</p>
  return nodes.map(node => <details className="node" key={node.name}>
    <summary><strong>{node.name}</strong><span className={'pill ' + node.state}>{states[node.state] || node.state}</span>
      <span className="sub">生效时间 {time(node.applied_at)}</span></summary>
    <div className="nodebody"><p>生效摘要 <code>{node.digest || '—'}</code></p>
      <h3>节点实际路由</h3><RouteTable routes={node.routes}/></div>
  </details>)
}

function History({history, rollback}) {
  if (!history.length) return <p className="empty">暂无配置变更记录</p>
  return <div className="scroll"><table><thead><tr><th>时间</th><th>操作</th><th>操作人</th><th>原因</th>{rollback && <th>恢复</th>}</tr></thead>
    <tbody>{history.map(item => <tr key={item.id}><td>{time(item.time)}</td>
      <td>{({publish:'发布', rollback:'回滚'})[item.action] || item.action}</td>
      <td>{item.actor}</td><td>{item.reason}</td>{rollback && <td><button className="link" onClick={() => rollback(item)}>回滚</button></td>}</tr>)}</tbody></table></div>
}

function ChangeDialog({draft, state, close, saved}) {
  const dialog = useRef(null)
  const [timeout, setTimeoutValue] = useState(draft.route?.timeout || '')
  const [reason, setReason] = useState('')
  const [preview, setPreview] = useState(null)
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const stale = state.version !== draft.version || state.mode !== 'etcd' || state.writable === false
  const rollback = Boolean(draft.record)
  const operation = rollback ? '回滚' : '发布'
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
      const body = {version: draft.version, reason: reason.trim(), ...(rollback
        ? {rollback_id: draft.record.id} : {route: draft.route.name, timeout: timeout.trim()})}
      if (preview === null) {
        const data = await api('preview', body)
        setPreview(data.changes || [])
      } else {
        await api(rollback ? 'rollback' : 'publish', body)
        saved(operation)
      }
    } catch (err) { setError(err.message) } finally { setBusy(false) }
  }
  return <dialog ref={dialog} aria-labelledby="dialog-title" onCancel={event => {event.preventDefault(); if (!busy) close()}}>
    <form onSubmit={submit}>
      <h2 id="dialog-title">{preview ? '确认' + operation : rollback ? '回滚路由配置' : '编辑路由超时'}</h2>
      <p className="sub">{rollback ? '恢复至 ' + time(draft.record.time) + ' 的变更之前。' : draft.route.name + ' · ' + draft.route.prefix}</p>
      {!rollback && <label>请求超时<input autoFocus required placeholder="例如 5s" value={timeout} readOnly={preview !== null} onChange={e => setTimeoutValue(e.target.value)}/></label>}
      <label>{operation}原因<textarea required rows="3" value={reason} readOnly={preview !== null} onChange={e => setReason(e.target.value)}/></label>
      {preview !== null && <section className="diff"><h3>变更预览</h3>{preview.length ? <ul>{preview.map((line, i) => <li key={i}>{line}</li>)}</ul> : <p>无配置差异</p>}</section>}
      {stale && <p role="alert" className="error">配置已更新，请关闭窗口并基于最新版本重新预览。</p>}
      {error && <p role="alert" className="error">{error}</p>}
      <footer><button type="button" disabled={busy} onClick={close}>取消</button>
        {preview !== null && <button type="button" disabled={busy} onClick={() => {setPreview(null); setError('')}}>返回编辑</button>}
        <button className="primary" disabled={busy || stale || !reason.trim() || (!rollback && !timeout.trim()) || preview?.length === 0}>
          {busy ? '处理中…' : preview !== null ? '确认' + operation : '预览变更'}</button></footer>
    </form>
  </dialog>
}

const tabs = ['路由配置', '节点状态', '变更历史']
function App() {
  const [state, setState] = useState(null)
  const [error, setError] = useState('')
  const [notice, setNotice] = useState('')
  const [updated, setUpdated] = useState('')
  const [tab, setTab] = useState(0)
  const [draft, setDraft] = useState(null)
  const latest = useRef(0)
  const refresh = useCallback(async () => {
    const sequence = ++latest.current
    try {
      const data = await api('state')
      if (latest.current !== sequence) return
      setState(data)
      setUpdated(new Date().toLocaleTimeString('zh-CN', {hour12:false}))
      setError('')
    } catch (err) { if (sequence === latest.current) setError(err.message) }
  }, [])
  useEffect(() => {
    let stopped = false, timer
    async function poll() {
      await refresh()
      if (!stopped) timer = window.setTimeout(poll, 5000)
    }
    poll()
    return () => { stopped = true; clearTimeout(timer); latest.current++ }
  }, [refresh])
  const routes = state?.routes || [], nodes = state?.nodes || [], history = state?.history || []
  const writable = state?.mode === 'etcd' && state.writable !== false
  return <>
    <header className="mast"><div className="mastinner"><span className="symbol" aria-hidden="true">⇄</span><strong>网关运维台</strong>
      {state && <span className="environment"><i/>{state.environment || '默认环境'}</span>}</div></header>
    <main><div className="titlebar"><div><h1>网关概览</h1><p className="sub">{updated ? '最近刷新 ' + updated + ' · 每 5 秒自动更新' : '正在读取网关配置'}</p></div>
      <button onClick={refresh}>刷新状态</button></div>
      {error && <div role="alert" className="error">状态读取失败 · {error}</div>}
      {notice && <div role="status" className="notice">{notice}</div>}
      {state && <>
        <section className="metrics" aria-label="网关摘要">
          <div><span>配置来源</span><strong>{state.mode === 'etcd' ? 'etcd' : '静态 YAML'}</strong><small>{writable ? '允许发布变更' : '只读模式'}</small></div>
          <div><span>路由总数</span><strong>{routes.length}</strong><small>当前配置</small></div>
          <div><span>已生效节点</span><strong>{nodes.filter(n => n.state === 'applied').length}<em> / {nodes.length}</em></strong><small>与当前配置一致</small></div>
        </section>
        <div className="meta"><span>配置版本 <code>{state.version || '—'}</code></span><span>摘要 <code>{state.digest || '—'}</code></span></div>
        <section className="panel"><nav aria-label="运维视图">{tabs.map((name, i) => <button key={name} type="button" aria-pressed={tab === i} onClick={() => setTab(i)}>{name}</button>)}</nav>
          {tab === 0 && <RouteTable routes={routes} edit={writable && (route => setDraft({route, version:state.version}))}/>}
          {tab === 1 && <Nodes nodes={nodes}/>}
          {tab === 2 && <History history={history} rollback={writable && (record => setDraft({record, version:state.version}))}/>}
        </section>
        {draft && <ChangeDialog draft={draft} state={state} close={() => setDraft(null)} saved={op => {setDraft(null); setNotice('配置已' + op + '，可在节点状态中查看生效进度。'); refresh()}}/>}
      </>}
    </main>
  </>
}

createRoot(document.getElementById('root')).render(<App/>)
