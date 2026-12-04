import React, { useCallback, useEffect, useRef, useState } from 'react'
import { Icon } from './widgets'

const permissions = {
  'routes.publish': '发布路由',
  'services.control': '管理服务流量',
  'config.rollback': '回滚配置',
  'cases.manage': '管理共享回归用例',
  'access.manage': '管理账号与角色',
}

export function Login({ api, signedIn }) {
  const [name, setName] = useState('')
  const [password, setPassword] = useState('')
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  async function submit(event) {
    event.preventDefault()
    setBusy(true)
    setError('')
    try {
      signedIn(await api('login', { username: name.trim(), password }))
    } catch (e) {
      setError(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <div className="login-screen">
      <form className="card login-form" onSubmit={submit}>
        <div className="login-brand">
          <Icon name="brand" />
          网关运维台
        </div>
        <h1>账号登录</h1>
        <label>
          账号
          <input
            required
            autoFocus
            autoComplete="username"
            value={name}
            onChange={(e) => setName(e.target.value)}
          />
        </label>
        <label>
          密码
          <input
            required
            type="password"
            autoComplete="current-password"
            value={password}
            onChange={(e) => setPassword(e.target.value)}
          />
        </label>
        {error && (
          <p className="error" role="alert">
            {error}
          </p>
        )}
        <button className="primary" disabled={busy}>
          {busy ? '正在登录…' : '登录'}
        </button>
      </form>
    </div>
  )
}

function AccessEditor({ draft, data, api, close, saved }) {
  const { action, revision } = draft
  const isRole = action.endsWith('_role'),
    deleting = action.startsWith('delete'),
    creating = action.startsWith('create')
  const noun = isRole ? '角色' : '账号'
  const [name, setName] = useState(draft.name || '')
  const [role, setRole] = useState(draft.role || '只读')
  const [password, setPassword] = useState('')
  const [disabled, setDisabled] = useState(!!draft.disabled)
  const [selected, setSelected] = useState(data.roles[draft.name] || [])
  const [error, setError] = useState('')
  const [busy, setBusy] = useState(false)
  const ref = useRef(null)
  useEffect(() => {
    const el = ref.current
    el.showModal()
    return () => el.close()
  }, [])
  async function submit(e) {
    e.preventDefault()
    setBusy(true)
    setError('')
    const fields = deleting ? {} : isRole ? { permissions: selected } : { role, password, disabled }
    try {
      await api('access', { action, revision, name: name.trim(), ...fields })
      saved()
    } catch (e) {
      setError(e.message)
    } finally {
      setBusy(false)
    }
  }
  return (
    <dialog
      ref={ref}
      aria-labelledby="access-title"
      onCancel={(e) => {
        e.preventDefault()
        if (!busy) close()
      }}
    >
      <form onSubmit={submit}>
        <h2 id="access-title">
          {deleting ? '删除' : creating ? '新增' : '编辑'}
          {noun}
        </h2>
        <div className="dialog-body">
          {deleting ? (
            <p>
              确认删除{noun}「{name}」？
            </p>
          ) : (
            <>
              <label>
                {noun}名称
                <input
                  required
                  maxLength={64}
                  value={name}
                  disabled={!creating}
                  onChange={(e) => setName(e.target.value)}
                />
              </label>
              {isRole ? (
                <fieldset className="access-grants">
                  <legend>角色权限</legend>
                  <label className="checkbox">
                    <input type="checkbox" disabled checked />
                    查看网关与运行试算（基础权限）
                  </label>
                  {data.permissions.map((key) => (
                    <label className="checkbox" key={key}>
                      <input
                        type="checkbox"
                        checked={selected.includes(key)}
                        onChange={(e) =>
                          setSelected(
                            e.target.checked ? [...selected, key] : selected.filter((p) => p !== key),
                          )
                        }
                      />
                      {permissions[key]}
                    </label>
                  ))}
                </fieldset>
              ) : (
                <>
                  <label>
                    角色
                    <select value={role} onChange={(e) => setRole(e.target.value)}>
                      {Object.keys(data.roles).map((r) => (
                        <option key={r}>{r}</option>
                      ))}
                    </select>
                  </label>
                  <label>
                    {creating ? '初始密码' : '重置密码（可选）'}
                    <input
                      type="password"
                      autoComplete="new-password"
                      required={creating}
                      minLength={10}
                      placeholder={creating ? '至少 10 个字符' : '留空沿用当前密码'}
                      value={password}
                      onChange={(e) => setPassword(e.target.value)}
                    />
                  </label>
                  <label className="checkbox">
                    <input
                      type="checkbox"
                      checked={disabled}
                      onChange={(e) => setDisabled(e.target.checked)}
                    />
                    停用账号
                  </label>
                </>
              )}
            </>
          )}
          {error && (
            <p className="error" role="alert">
              {error}
            </p>
          )}
        </div>
        <footer>
          <button type="button" onClick={close} disabled={busy}>
            取消
          </button>
          <button className={deleting ? 'destructive' : 'primary'} disabled={busy}>
            {busy ? '保存中…' : deleting ? '确认删除' : '保存'}
          </button>
        </footer>
      </form>
    </dialog>
  )
}

export function Access({ api, refreshUser }) {
  const [tab, setTab] = useState('users'),
    [data, setData] = useState(null),
    [error, setError] = useState(''),
    [draft, setDraft] = useState(null)
  const load = useCallback(async () => {
    try {
      const d = await api('access')
      setData(d)
      setError('')
    } catch (e) {
      setData(null)
      setError(e.message)
    }
  }, [api])
  useEffect(() => {
    load()
  }, [load])
  const users = tab === 'users'
  function edit(action, item = {}) {
    setDraft({ ...item, action, revision: data.revision })
  }
  return (
    <section className="card access-panel">
      <div className="cardhead">
        <div className="segment" role="group" aria-label="管理对象">
          <button aria-pressed={users} onClick={() => setTab('users')}>
            账号管理
          </button>
          <button aria-pressed={!users} onClick={() => setTab('roles')}>
            角色与权限
          </button>
        </div>
        <div className="actions">
          <button onClick={load}>刷新列表</button>
          {data && (
            <button className="primary" onClick={() => edit(users ? 'create_user' : 'create_role')}>
              <Icon name="add" size={14} />
              {users ? '新增账号' : '新增角色'}
            </button>
          )}
        </div>
      </div>
      {error && (
        <p className="error" role="alert">
          {error}
        </p>
      )}
      {data ? (
        <div className="scroll">
          <table>
            <thead>
              <tr>
                {(users ? ['账号', '角色', '状态', '操作'] : ['角色', '权限', '操作']).map((h) => (
                  <th key={h}>{h}</th>
                ))}
              </tr>
            </thead>
            <tbody>
              {users
                ? data.users.map((u) => (
                    <tr key={u.name}>
                      <td className="strong">{u.name}</td>
                      <td>{u.role}</td>
                      <td>{u.disabled ? '已停用' : '启用中'}</td>
                      <td>
                        <div className="actions">
                          <button className="link" onClick={() => edit('update_user', u)}>
                            编辑
                          </button>
                          <button className="link danger" onClick={() => edit('delete_user', u)}>
                            删除
                          </button>
                        </div>
                      </td>
                    </tr>
                  ))
                : Object.entries(data.roles).map(([name, keys]) => (
                    <tr key={name}>
                      <td className="strong">{name}</td>
                      <td>{['查看网关与运行试算', ...keys.map((k) => permissions[k])].join('、')}</td>
                      <td>
                        {data.builtin.includes(name) ? (
                          '内置角色'
                        ) : (
                          <div className="actions">
                            <button className="link" onClick={() => edit('update_role', { name })}>
                              编辑
                            </button>
                            <button className="link danger" onClick={() => edit('delete_role', { name })}>
                              删除
                            </button>
                          </div>
                        )}
                      </td>
                    </tr>
                  ))}
            </tbody>
          </table>
        </div>
      ) : (
        !error && <p className="empty">正在读取账号与角色…</p>
      )}
      {draft && data && (
        <AccessEditor
          draft={draft}
          data={data}
          api={api}
          close={() => setDraft(null)}
          saved={() => {
            setDraft(null)
            load()
            refreshUser()
          }}
        />
      )}
    </section>
  )
}
