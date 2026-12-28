import React, { useState } from 'react'
import { instancePolicy, reportedControlID, routeRole, serviceImpact } from './telemetry'
import { FilterChoices, Icon, Search } from './widgets'

function routeLabels(routes, service) {
  return routes.map((r) => r.name + '（' + routeRole(r, service) + '）').join('、') || '无'
}

const DISCOVERY_SOURCES = {
  static: '静态配置',
  etcd: 'etcd 注册中心',
  consul: 'Consul 注册中心',
  nacos: 'Nacos 注册中心',
  k8s: 'Kubernetes',
}

function source(s) {
  return DISCOVERY_SOURCES[s] || s || '未知来源'
}
function registry(report) {
  if (report.source === 'static') return '已配置'
  return (
    { up: '已注册 · 上线', draining: '已注册 · 排空中', down: '已注册 · 下线' }[report.instance.status] ||
    report.instance.status ||
    '状态未知'
  )
}
export default function Services({ inventory, nodes, canWrite, create, control, openRoutes, configError }) {
  const [search, setSearch] = useState(''),
    [filter, setFilter] = useState(''),
    [selected, setSelected] = useState('')
  const filtered = inventory.services.filter(
    (s) =>
      s.name.toLowerCase().includes(search.trim().toLowerCase()) &&
      (!filter || (filter === 'referenced' ? !s.sources.size && s.routes.length : s.sources.has(filter))),
  )
  const detail = filtered.find((s) => s.name === selected)
  const instances = new Map()
  for (const { reports } of detail?.instances.values() || []) {
    for (const { source, instance } of reports) {
      const id = reportedControlID(instance, source)
      if (id) instances.set(id, { id })
    }
  }
  for (const item of detail?.control?.instances || []) instances.set(item.id, item)
  const breakerMap = new Map()
  for (const n of nodes || []) {
    for (const b of n.circuit_breakers || []) {
      breakerMap.set(`${n.name}\0${b.service}\0${b.instance_id}`, b)
    }
  }
  return (
    <>
      <section className="card">
        <div className="cardhead">
          <h2>
            <Icon name="services" />
            服务清单 <small>{inventory.services.length}</small>
          </h2>
          <span className="caption">
            发现数据覆盖 {inventory.available}/{nodes.length} 个节点
          </span>
        </div>
        <div className="filters">
          <Search label="搜索服务名称" value={search} set={setSearch} />
          <FilterChoices
            label="发现来源"
            value={filter}
            set={setFilter}
            options={{
              '': '全部',
              ...DISCOVERY_SOURCES,
              referenced: '仅路由引用',
            }}
          />
        </div>
        {filtered.length ? (
          <div className="scroll">
            <table>
              <thead>
                <tr>
                  <th>服务名称</th>
                  <th>发现来源</th>
                  <th>流量策略</th>
                  <th>已观测实例</th>
                  <th>关联路由</th>
                  <th>操作</th>
                </tr>
              </thead>
              <tbody>
                {filtered.map((s) => (
                  <tr key={s.name} className={detail === s ? 'rowselected' : ''}>
                    <td className="strong">{s.name}</td>
                    <td>
                      {[...s.sources].map(source).join('、') || (s.routes.length ? '仅路由引用' : '控制记录')}
                    </td>
                    <td>{configError ? '未知' : s.control?.paused ? '已暂停' : '允许流量'}</td>
                    <td>{inventory.available ? s.instances.size : '未知'}</td>
                    <td>
                      {configError ? '未知' : s.routes.length}
                      {!configError && s.routes.length > 0 && (
                        <small className="protocol">
                          主服务 {s.routes.filter((r) => r.service === s.name).length} · 灰度候选{' '}
                          {s.routes.filter((r) => r.canary_services?.includes(s.name)).length}
                        </small>
                      )}
                    </td>
                    <td>
                      <button className="link" onClick={() => setSelected(detail === s ? '' : s.name)}>
                        {detail === s ? '收起' : '查看详情'}
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          </div>
        ) : (
          <p className="empty">
            {search || filter
              ? '没有匹配的服务'
              : inventory.available
                ? '暂无已发现或已引用的服务'
                : '暂无可用的服务发现数据'}
          </p>
        )}
      </section>
      {detail && (
        <section className="card">
          <div className="cardhead">
            <h2>
              <Icon name="services" />
              {detail.name}
            </h2>
            <div className="actions">
              {!configError && <button onClick={() => openRoutes(detail.name)}>查看关联路由</button>}
              {create && (
                <button className="primary" onClick={() => create(detail.name)}>
                  新增关联路由
                </button>
              )}
            </div>
          </div>
          <div className="service-context">
            <b>关联路由</b> {configError ? '未知' : routeLabels(detail.routes, detail.name)}
          </div>
          <div className="service-policy">
            <span>
              服务流量 <b>{configError ? '未知' : detail.control?.paused ? '已暂停' : '允许流量'}</b>
            </span>
            {canWrite && (
              <button
                onClick={() =>
                  control(detail.control?.paused ? 'service_resume' : 'service_pause', detail.name)
                }
              >
                {detail.control?.paused ? '恢复服务' : '暂停服务'}
              </button>
            )}
          </div>
          {instances.size > 0 && (
            <div className="scroll">
              <table>
                <thead>
                  <tr>
                    <th>实例 ID</th>
                    <th>期望流量策略</th>
                    <th>覆盖权重</th>
                    {canWrite && <th>操作</th>}
                  </tr>
                </thead>
                <tbody>
                  {[...instances.values()].map((i) => (
                    <tr key={i.id}>
                      <td>{i.id}</td>
                      <td>{configError ? '未知' : instancePolicy(detail.control?.paused, i)}</td>
                      <td>{configError ? '未知' : (i.weight ?? '跟随服务发现')}</td>
                      {canWrite && (
                        <td>
                          <div className="actions">
                            <button
                              className="link"
                              onClick={() =>
                                control(i.offline ? 'instance_online' : 'instance_offline', detail.name, i.id)
                              }
                            >
                              {i.offline ? '恢复实例流量' : '摘流实例'}
                            </button>
                            <button
                              className="link"
                              onClick={() => control('instance_weight', detail.name, i.id, i.weight)}
                            >
                              调整权重
                            </button>
                          </div>
                        </td>
                      )}
                    </tr>
                  ))}
                </tbody>
              </table>
            </div>
          )}
          <h3 className="table-title">各节点发现的实例</h3>
          {detail.instances.size ? (
            <div className="scroll">
              <table>
                <thead>
                  <tr>
                    <th>实例地址 / ID</th>
                    <th>观测节点</th>
                    <th>来源 / 状态</th>
                    <th>熔断器</th>
                    <th>权重</th>
                    <th>版本</th>
                  </tr>
                </thead>
                <tbody>
                  {[...detail.instances.entries()].flatMap(([key, { instance, reports }]) =>
                    reports.map((r, i) => {
                      const bareSvc = detail.name.includes('.') ? detail.name.split('.')[0] : detail.name
                      const cb =
                        (r.instance.control_id &&
                          breakerMap.get(`${r.node}\0${detail.name}\0${r.instance.control_id}`)) ||
                        breakerMap.get(`${r.node}\0${detail.name}\0${r.instance.id}`) ||
                        (bareSvc !== detail.name &&
                          ((r.instance.control_id &&
                            breakerMap.get(`${r.node}\0${bareSvc}\0${r.instance.control_id}`)) ||
                            breakerMap.get(`${r.node}\0${bareSvc}\0${r.instance.id}`))) ||
                        null
                      const cbState = typeof cb?.state === 'string' && cb.state ? cb.state : 'unknown'
                      return (
                        <tr key={JSON.stringify([key, r.node, r.instance.id])}>
                          {i === 0 && (
                            <td rowSpan={reports.length}>
                              <b>
                                {(instance.host || '').includes(':')
                                  ? '[' + instance.host + ']'
                                  : instance.host}
                                :{instance.port}
                              </b>
                              <small className="protocol">{instance.control_id || instance.id || '—'}</small>
                            </td>
                          )}
                          <td>{r.node}</td>
                          <td>
                            {source(r.source)} · {registry(r)}
                          </td>
                          <td>
                            {cb ? (
                              <span
                                className={
                                  'gov-pill ' +
                                  (cbState === 'open'
                                    ? 'cb'
                                    : cbState === 'half_open'
                                      ? 'limit'
                                      : 'cache')
                                }
                              >
                                {cbState.toUpperCase()} ({cb.failures}/{cb.threshold})
                              </span>
                            ) : (
                              <span className="muted">—</span>
                            )}
                          </td>
                          <td>{r.instance.weight ?? '—'}</td>
                          <td>{r.instance.version || '—'}</td>
                        </tr>
                      )
                    }),
                  )}
                </tbody>
              </table>
            </div>
          ) : (
            <p className="empty">{inventory.available ? '尚未观测到实例' : '实例信息未知'}</p>
          )}
          {detail.sources.has('static') && (
            <div className="chartfoot">静态实例来自节点配置，未进行主动健康探测。</div>
          )}
        </section>
      )}
    </>
  )
}

export function ServiceImpact({ state, change, refreshError }) {
  const routes = (state.routes || []).filter((r) => routeRole(r, change.service))
  const nodes = serviceImpact(state.nodes || [], state.service_controls, change)
  return (
    <section className="diff service-impact">
      <h3>服务影响预览</h3>
      <p>配置关联路由 · {state.configuration_error ? '未知' : routeLabels(routes, change.service)}</p>
      <p>按节点最近上报的发现状态估算。变更后包含已发布、等待节点生效的流量策略。</p>
      {refreshError ? (
        <p role="alert">状态刷新失败，实例数未知。</p>
      ) : nodes.length ? (
        <div className="scroll">
          <table>
            <thead>
              <tr>
                <th>网关节点</th>
                <th>可选实例（当前 → 变更后）</th>
                <th>影响</th>
              </tr>
            </thead>
            <tbody>
              {nodes.map((n) => (
                <tr key={n.name}>
                  <td>{n.name}</td>
                  <td>
                    {n.before ?? '未知'} → <b>{n.after ?? '未知'}</b>
                  </td>
                  <td>
                    {n.reason ||
                      (n.after == null ? (
                        '缺少已发布策略'
                      ) : n.after === 0 && n.before > 0 ? (
                        <strong className="danger">将失去全部可选实例</strong>
                      ) : n.after === 0 ? (
                        '无可选实例'
                      ) : (
                        '仍有可选实例'
                      ))}
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      ) : (
        <p>暂无节点上报，实例数未知。</p>
      )}
    </section>
  )
}
