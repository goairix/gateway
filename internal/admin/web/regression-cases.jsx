import React, { useEffect, useState } from 'react'

const statuses = {
  drift: '当前结果偏离基线',
  introduced: '草稿引入差异',
  fixed: '草稿恢复基线',
  changed: '草稿改变已有差异',
}

function privateCases(key) {
  const items = JSON.parse(localStorage.getItem(key) || '[]')
  if (!Array.isArray(items) || items.some((item) => !item?.name || !item.path || !item.expected?.outcome)) {
    throw new Error('本机用例数据格式无效')
  }
  return { cases: items }
}

export default function RegressionCases({
  api,
  version,
  draft,
  mode,
  environment,
  writable,
  preview,
  disabled,
  path,
  baseline,
  Result,
}) {
  const local = mode === 'static'
  const key = 'gateway-admin:route-cases:' + environment
  const [catalog, setCatalog] = useState(null)
  const [name, setName] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const [refresh, setRefresh] = useState(0)
  const [report, setReport] = useState(null)
  const payload = JSON.stringify({ version, draft })
  useEffect(() => {
    let active = true
    setCatalog(null)
    setReport(null)
    setError('')
    async function load() {
      try {
        const value = local ? privateCases(key) : await api('cases')
        if (active) setCatalog(value)
      } catch (e) {
        if (active) setError(e.message)
      }
    }
    load()
    const sync = (e) => {
      if (e.key === key) setRefresh((n) => n + 1)
    }
    if (local) window.addEventListener('storage', sync)
    return () => {
      active = false
      window.removeEventListener('storage', sync)
    }
  }, [api, local, key, refresh])
  useEffect(() => {
    if (!preview || disabled || !catalog) return
    let active = true
    setReport(null)
    setError('')
    api('cases/run', { ...JSON.parse(payload), ...(local && { cases: catalog.cases }) })
      .then((result) => {
        if (active) setReport({ payload, result })
      })
      .catch((e) => {
        if (active) setError(e.message)
      })
    return () => {
      active = false
    }
  }, [api, preview, disabled, catalog, payload, local])
  async function change(action, target) {
    setError('')
    setBusy(true)
    setReport(null)
    try {
      if (local) {
        const items = privateCases(key).cases
        let next
        if (action === 'save') {
          if (items.some((item) => item.name === target)) throw new Error('用例名称已存在')
          next = [...items, { name: target, path, expected: baseline }]
          if (new Blob([JSON.stringify(next)]).size > 24 * 1024)
            throw new Error('本机用例已达 24 KiB，请先移除旧用例')
        } else next = items.filter((item) => item.name !== target)
        localStorage.setItem(key, JSON.stringify(next))
      } else {
        await api('cases/' + action, {
          name: target,
          revision: catalog.revision,
          ...(action === 'save' && { version, path }),
        })
      }
      if (action === 'save') setName('')
      setRefresh((n) => n + 1)
    } catch (e) {
      setError(e.message)
    } finally {
      setBusy(false)
    }
  }
  async function run() {
    setError('')
    setReport(null)
    setBusy(true)
    try {
      const result = await api('cases/run', {
        version,
        draft,
        ...(local && { cases: privateCases(key).cases }),
      })
      setReport({ payload, result })
    } catch (e) {
      setError(e.message)
    } finally {
      setBusy(false)
    }
  }
  const result = !disabled && report?.payload === payload && report.result
  const editable = local || writable
  return (
    <section className="regression-suite">
      <h3>路由回归用例</h3>
      <p className="sub">
        {local ? '用例仅保存在本浏览器。' : '此环境的账号共享用例。'}
        保存时以当前配置的试算结果为基线，请使用示例查询参数。
      </p>
      {editable && baseline && (
        <div className="trial-input">
          <label>
            用例名称
            <input
              value={name}
              maxLength={80}
              onChange={(e) => setName(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') e.preventDefault()
              }}
            />
          </label>
          <button
            type="button"
            disabled={disabled || busy || !catalog || !name.trim()}
            onClick={() => change('save', name.trim())}
          >
            保存当前试算
          </button>
        </div>
      )}
      <div className="actions">
        <button type="button" disabled={disabled || busy || !catalog?.cases.length} onClick={run}>
          {draft ? '比较草稿与当前配置' : '比较当前配置与基线'}
        </button>
        <button type="button" disabled={busy} onClick={() => setRefresh((n) => n + 1)}>
          刷新用例
        </button>
      </div>
      {catalog && (
        <details>
          <summary>管理用例（{catalog.cases.length}）</summary>
          {!catalog.cases.length && <p>试算一个路径后可将结果保存为用例。</p>}
          {catalog.cases.map((item) => (
            <p key={item.name} className="case-item">
              <span>
                {item.name} · <code>{item.path}</code>
              </span>
              {editable && (
                <button type="button" disabled={busy || disabled} onClick={() => change('delete', item.name)}>
                  删除
                </button>
              )}
            </p>
          ))}
        </details>
      )}
      {preview && !disabled && !result && !error && <p role="status">正在检查草稿影响的回归用例…</p>}
      {error && (
        <p role="alert" className="error">
          {error}
        </p>
      )}
      {result && (
        <div role="status">
          <p>
            已运行 {result.total} 条用例，{result.differences.length} 条{draft ? '受草稿影响' : '偏离基线'}。
          </p>
          {result.differences.map((item) => (
            <details key={item.name}>
              <summary>
                {item.name} · {statuses[item.status]} · <code>{item.path}</code>
              </summary>
              <div className="trial-results">
                <Result title="保存的基线" result={item.expected} />
                <Result title="当前配置" result={item.current} />
                {item.draft && <Result title="未发布草稿" result={item.draft} />}
              </div>
            </details>
          ))}
        </div>
      )}
    </section>
  )
}
