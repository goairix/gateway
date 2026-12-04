import React, { useState } from 'react'
import RegressionCases from './regression-cases'

function Result({ title, result }) {
  return (
    <div className="trial-result">
      <h4>{title}</h4>
      {result.outcome !== 'matched' ? (
        <p>
          {{
            health: '节点健康检查，不转发',
            redirect: '请求会重定向到健康检查路径',
            invalid_health: '配置中的健康检查路径无效',
          }[result.outcome] || '未命中业务路由'}
        </p>
      ) : (
        <dl>
          <dt>命中路由</dt>
          <dd>
            {result.route} · <code>{result.prefix}</code>
          </dd>
          <dt>{result.canary_services?.length ? '默认服务' : '目标服务'}</dt>
          <dd>{result.service}</dd>
          {result.canary_services?.length > 0 && (
            <>
              <dt>灰度候选</dt>
              <dd>{result.canary_services.join('、')}（依请求头或权重分流）</dd>
            </>
          )}
          <dt>上游路径</dt>
          <dd>
            <code>{result.upstream}</code>
          </dd>
          <dt>路由鉴权</dt>
          <dd>
            {
              {
                required: '必须鉴权',
                optional: '可选鉴权',
                none: '无需鉴权',
                unavailable: '方案不可用，未执行鉴权',
              }[result.auth_mode]
            }{' '}
            {result.auth_scheme}
          </dd>
        </dl>
      )}
    </div>
  )
}

export default function RouteTrial({
  api,
  version,
  draft,
  initialPath,
  mode,
  environment,
  writable,
  preview,
  disabled = false,
}) {
  const [path, setPath] = useState(initialPath || '/')
  const [reply, setReply] = useState(null)
  const [busy, setBusy] = useState(false)
  const payload = JSON.stringify({ version, path, draft })
  const displayed = reply?.payload === payload && !disabled ? reply : null
  async function run() {
    if (busy || disabled || !path) return
    setBusy(true)
    try {
      const result = await api('routes/simulate', JSON.parse(payload))
      setReply({ payload, result })
    } catch (e) {
      setReply({ payload, error: e.message })
    } finally {
      setBusy(false)
    }
  }
  return (
    <section className="route-trial">
      <div className="trial-runner">
        <h3>路由试算</h3>
        <div className="trial-input">
          <label>
            请求路径（可含查询参数）
            <input
              value={path}
              placeholder="/v1/users/info?x=1"
              onChange={(e) => setPath(e.target.value)}
              onKeyDown={(e) => {
                if (e.key === 'Enter') {
                  e.preventDefault()
                  run()
                }
              }}
            />
          </label>
          <button type="button" onClick={run} disabled={!path || busy || disabled}>
            {busy ? '试算中…' : '试算路径'}
          </button>
        </div>
        {displayed?.error && (
          <p role="alert" className="error">
            {displayed.error}
          </p>
        )}
        {displayed?.result && (
          <div className="trial-results" role="status">
            <Result title="当前配置" result={displayed.result.current} />
            {displayed.result.draft && <Result title="未发布草稿" result={displayed.result.draft} />}
          </div>
        )}
      </div>
      <RegressionCases
        api={api}
        {...{ version, draft, mode, environment, writable, preview, disabled, path }}
        baseline={displayed?.result?.current}
        Result={Result}
      />
    </section>
  )
}
