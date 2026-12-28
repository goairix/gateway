// Only finished 15-second buckets have a stable denominator for requests/second.
export const bucketMs = 15000

export function trafficWindow(nodes, minutes, now) {
  const end = Math.floor(now / bucketMs) * bucketMs
  const slots = Array.from({ length: minutes * 4 }, (_, i) => ({
    start: end - (minutes * 4 - i) * bucketMs,
    requests: 0,
    errors: 0,
    duration: 0,
    coverage: 0,
  }))
  const loads = nodes.map((node) => {
    const disabled = node.state !== 'unreachable' && node.traffic_enabled === false
    const traffic = disabled || node.state === 'unreachable' ? null : node.traffic
    let count = 0,
      requests = 0
    const buckets = traffic?.buckets || []
    const current = Date.parse(buckets.at(-1)?.start)
    const startup = Date.parse(traffic?.started_at)
    for (const bucket of buckets) {
      const start = Date.parse(bucket.start)
      if (start === current || start < startup) continue
      const i = (start - slots[0].start) / bucketMs
      const slot = slots[i]
      if (!slot || ![bucket.requests, bucket.errors, bucket.duration_ms].every(Number.isFinite)) continue
      slot.requests += bucket.requests
      slot.errors += bucket.errors
      slot.duration += bucket.duration_ms
      slot.coverage++
      requests += bucket.requests
      count++
    }
    return {
      name: node.name,
      disabled,
      requests,
      count,
      active: traffic?.active,
      total: traffic?.total,
      errors: traffic?.errors,
      started: traffic?.started_at,
    }
  })
  const reported = slots.filter((slot) => slot.coverage)
  const requests = reported.reduce((n, s) => n + s.requests, 0)
  const errors = reported.reduce((n, s) => n + s.errors, 0)
  const duration = reported.reduce((n, s) => n + s.duration, 0)
  return {
    slots,
    loads,
    requests,
    errors,
    qps: reported.length ? requests / (15 * reported.length) : null,
    latency: requests ? duration / requests : null,
    errorRate: requests ? (errors * 100) / requests : null,
    reporters: loads.filter((n) => n.count).length,
    observations: reported.reduce((n, s) => n + s.coverage, 0),
    expected: nodes.length * slots.length,
  }
}

export function serviceInventory(routes, nodes, controls = []) {
  const services = new Map()
  function service(name) {
    if (!services.has(name))
      services.set(name, { name, routes: [], sources: new Set(), instances: new Map() })
    return services.get(name)
  }
  for (const control of controls || []) service(control.service).control = control
  for (const route of routes) {
    for (const name of new Set([route.service, ...(route.canary_services || [])])) {
      service(name).routes.push(route)
    }
  }
  const available = nodes.filter((n) => n.state !== 'unreachable' && n.discovery?.available)
  for (const node of available) {
    const discovery = node.discovery
    for (const entry of discovery.services || []) {
      const item = service(entry.name)
      item.sources.add(discovery.source)
      for (const instance of entry.instances || []) {
        const key = JSON.stringify([instance.host, instance.port, instance.control_id || instance.id])
        if (!item.instances.has(key)) item.instances.set(key, { instance, reports: [] })
        item.instances.get(key).reports.push({ node: node.name, source: discovery.source, instance })
      }
    }
  }
  return {
    available: available.length,
    services: [...services.values()].sort((a, b) => a.name.localeCompare(b.name)),
  }
}

export function instancePolicy(paused, instance) {
  if (paused) return '服务已暂停'
  if (instance.offline) return '已摘流'
  if (instance.weight === 0) return '权重为 0 · 停止分流'
  return '按发现状态分流'
}

export function routeRole(route, service) {
  const primary = route.service === service
  if (route.canary_services?.includes(service)) return primary ? '主服务、灰度候选' : '灰度候选'
  return primary ? '主服务' : ''
}

export function reportedControlID(instance, source) {
  return instance.control_id || (source && source !== 'static' ? instance.id : '')
}

function selectableCount(instances, policy) {
  if (policy?.paused) return 0
  const overrides = new Map(policy?.instances?.map((i) => [i.id, i]))
  return instances.filter((i) => {
    const override = overrides.get(i.control_id || i.id)
    return i.status === 'up' && !override?.offline && override?.weight !== 0
  }).length
}

export function serviceImpact(nodes, controls, change) {
  const desired = controls?.find((c) => c.service === change.service)
  const next = { ...desired }
  if (change.operation === 'service_pause' || change.operation === 'service_resume') {
    next.paused = change.operation === 'service_pause'
  } else {
    const target = { ...desired?.instances?.find((i) => i.id === change.instance_id), id: change.instance_id }
    if (change.operation === 'instance_weight') target.weight = change.weight
    else target.offline = change.operation === 'instance_offline'
    next.instances = [...(desired?.instances || []).filter((i) => i.id !== target.id), target]
  }
  return nodes.map((node) => {
    const { discovery, name } = node
    if (node.state === 'unreachable') return { name, reason: '节点不可达' }
    if (!discovery?.available) return { name, reason: '服务发现不可用或未上报' }
    if (!Array.isArray(node.service_controls)) return { name, reason: '节点未上报生效策略' }
    if (!Array.isArray(discovery.services)) return { name, reason: '缺少服务清单' }
    const service = discovery.services.find((s) => s.name === change.service)
    const instances = service ? service.instances : []
    if (
      !Array.isArray(instances) ||
      instances.some((i) => !i.status || !reportedControlID(i, discovery.source))
    ) {
      return { name, reason: '实例状态或管控标识未上报' }
    }
    const current = node.service_controls.find((c) => c.service === change.service)
    return {
      name,
      before: selectableCount(instances, current),
      after: Array.isArray(controls) ? selectableCount(instances, next) : null,
    }
  })
}
