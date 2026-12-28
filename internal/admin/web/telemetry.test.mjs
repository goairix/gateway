import assert from 'node:assert/strict'
import test from 'node:test'
import { serviceInventory, trafficWindow } from './telemetry.js'

const end = Date.parse('2026-12-03T12:00:00Z')
const stamp = (offset) => new Date(end + offset * 15000).toISOString()
const bucket = (i, requests, errors, duration_ms) => ({ start: stamp(i), requests, errors, duration_ms })

test('time series discards partial intervals and keeps missing coverage distinct from zero', () => {
  const stats = trafficWindow(
    [
      {
        name: 'a',
        traffic: {
          started_at: stamp(-3.5),
          buckets: [bucket(-4, 10, 1, 90), bucket(-3, 0, 0, 0), bucket(-2, 6, 1, 180), bucket(-1, 5, 0, 25)],
        },
      },
      {
        name: 'b',
        traffic: { started_at: stamp(-20), buckets: [bucket(-2, 24, 2, 120), bucket(0, 12, 2, 20)] },
      },
      { name: 'c', state: 'unreachable' },
    ],
    5,
    end,
  )
  assert.equal(stats.observations, 3)
  assert.equal(stats.expected, 60)
  assert.equal(stats.requests, 30)
  assert.equal(stats.errors, 3)
  assert.equal(stats.qps, 1)
  assert.equal(stats.latency, 10)
  assert.equal(stats.slots.at(-2).coverage, 2)
  assert.equal(stats.slots.at(-3).coverage, 1)
  assert.equal(stats.slots.at(-1).coverage, 0)
  assert.equal(trafficWindow([], 15, end).qps, null)
})

test('15-minute window contains 60 complete buckets and skips the live bucket', () => {
  const buckets = Array.from({ length: 61 }, (_, i) => bucket(i - 60, 1, 0, 5))
  const stats = trafficWindow([{ traffic: { started_at: stamp(-61), buckets } }], 15, end)
  assert.equal(stats.requests, 60)
  assert.equal(stats.observations, 60)
})

test('service inventory merges instances across gateways and keeps route-only and controlled services', () => {
  const instances = [{ id: 'test', control_id: 'stable', host: '127.0.0.1', port: 8080 }]
  const node = { discovery: { available: true, source: 'etcd', services: [{ name: 'api', instances }] } }
  const data = serviceInventory(
    [{ name: 'test', service: 'unseen' }],
    [
      { ...node, name: 'a' },
      {
        name: 'b',
        discovery: {
          ...node.discovery,
          services: [{ name: 'api', instances: [{ ...instances[0], id: 'local-1' }] }],
        },
      },
      { ...node, state: 'unreachable' },
    ],
    [{ service: 'paused', paused: true }],
  )
  assert.equal(data.available, 2)
  assert.deepEqual(
    data.services.map((s) => s.name),
    ['api', 'paused', 'unseen'],
  )
  assert.equal(data.services[0].instances.size, 1)
  assert.equal([...data.services[0].instances.values()][0].reports.length, 2)
  assert.equal(data.services[1].control.paused, true)
})

test('desired service and instance policy reflects pause, offline and zero weight', async () => {
  const { instancePolicy } = await import('./telemetry.js')
  assert.equal(instancePolicy(true, { weight: 5 }), '服务已暂停')
  assert.equal(instancePolicy(false, { offline: true, weight: 5 }), '已摘流')
  assert.equal(instancePolicy(false, { weight: 0 }), '权重为 0 · 停止分流')
  assert.equal(instancePolicy(false, {}), '按发现状态分流')
})

test('disabled, unreachable and idle nodes have distinct traffic states', () => {
  const idle = { active: 0, total: 0, buckets: [bucket(-1, 0, 0, 0), bucket(0, 0, 0, 0)] }
  const { loads, qps, reporters } = trafficWindow(
    [
      { traffic_enabled: false },
      { state: 'unreachable' },
      { traffic: idle }, // An older reporting node omits the switch.
    ],
    5,
    end,
  )
  assert.deepEqual(
    loads.map((n) => [n.disabled, n.active]),
    [
      [true, undefined],
      [false, undefined],
      [false, 0],
    ],
  )
  assert.equal(reporters, 1)
  assert.equal(qps, 0)
})

test('canary references include services with no discovered instance and keep both roles on one route', async () => {
  const { routeRole } = await import('./telemetry.js')
  const route = { name: 'invoices', service: 'api', canary_services: ['api', 'beta', 'beta'] }
  const { services } = serviceInventory([route], [])
  assert.deepEqual(
    services.map((s) => [s.name, s.routes.length, routeRole(route, s.name)]),
    [
      ['api', 1, '主服务、灰度候选'],
      ['beta', 1, '灰度候选'],
    ],
  )
  assert.equal(routeRole(route, 'unrelated'), '')
})

test('impact uses each active policy for current counts and preserves pending controls in the draft', async () => {
  const { serviceImpact } = await import('./telemetry.js')
  const instances = [
    { id: 'local-1', control_id: 'first', status: 'up', weight: 0 },
    { id: 'local-2', control_id: 'second', status: 'up' },
    { id: 'dead', control_id: 'third', status: 'down' },
  ]
  const desired = [{ service: 'api', instances: [{ id: 'second', offline: true }] }]
  const node = {
    name: 'one',
    discovery: { source: 'static', available: true, services: [{ name: 'api', instances }] },
    service_controls: desired,
  }
  const pending = { ...node, name: 'two', service_controls: [] }
  const impact = (operation, weight, controls = desired, instance_id = 'first') =>
    serviceImpact([node, pending], controls, { operation, service: 'api', instance_id, weight }).map((n) => [
      n.before,
      n.after,
    ])
  assert.deepEqual(impact('instance_offline'), [
    [1, 0],
    [2, 0],
  ])
  assert.deepEqual(impact('instance_weight', 0), [
    [1, 0],
    [2, 0],
  ])
  assert.deepEqual(impact('instance_weight', 5), [
    [1, 1],
    [2, 1],
  ])
  assert.deepEqual(impact('service_pause'), [
    [1, 0],
    [2, 0],
  ])
  assert.deepEqual(impact('service_resume', null, [{ ...desired[0], paused: true }]), [
    [1, 1],
    [2, 1],
  ])
  assert.deepEqual(impact('instance_online', null, desired, 'second'), [
    [1, 2],
    [2, 2],
  ])
  assert.deepEqual(impact('instance_online', null, desired, 'third'), [
    [1, 1],
    [2, 1],
  ])
  const zero = [{ service: 'api', instances: [{ id: 'first', weight: 0 }, ...desired[0].instances] }]
  assert.deepEqual(impact('instance_weight', null, zero), [
    [1, 1],
    [2, 1],
  ])
  assert.deepEqual(impact('instance_offline', null, [{ ...desired[0], paused: true }]), [
    [1, 0],
    [2, 0],
  ])
})

test('impact distinguishes a reported empty service inventory from incomplete reports', async () => {
  const { serviceImpact } = await import('./telemetry.js')
  const node = {
    name: 'node',
    service_controls: [],
    discovery: { source: 'static', available: true, services: [] },
  }
  const changes = { operation: 'service_pause', service: 'missing' }
  const [empty, ...incomplete] = serviceImpact(
    [
      node,
      { ...node, state: 'unreachable' },
      { ...node, service_controls: null },
      { ...node, discovery: { ...node.discovery, available: false } },
      { ...node, discovery: null },
      {
        ...node,
        discovery: {
          ...node.discovery,
          services: [{ name: 'missing', instances: [{ id: 'index-0', status: 'up' }] }],
        },
      },
    ],
    [],
    changes,
  )
  assert.deepEqual([empty.before, empty.after], [0, 0])
  assert.ok(incomplete.every((n) => n.reason && n.before == null && n.after == null))
})

test('static and etcd reports for one service merge by address and stable selector but count slots per node', async () => {
  const { serviceImpact } = await import('./telemetry.js')
  const instance = { host: '127.0.0.1', port: 80, status: 'up', control_id: 'endpoint', id: 'api-0' }
  function node(name, source, instances) {
    return {
      name,
      service_controls: [],
      discovery: { source, available: true, services: [{ name: 'api', instances }] },
    }
  }
  const nodes = [
    node('a', 'static', [instance, { ...instance, id: 'api-1' }]),
    node('b', 'etcd', [{ ...instance, id: 'endpoint' }]),
  ]
  const [service] = serviceInventory([], nodes).services
  assert.deepEqual([...service.sources].sort(), ['etcd', 'static'])
  assert.equal(service.instances.size, 1)
  assert.equal([...service.instances.values()][0].reports.length, 3)
  const change = { operation: 'instance_offline', instance_id: 'endpoint', service: 'api' }
  assert.deepEqual(
    serviceImpact(nodes, [], change).map((n) => [n.before, n.after]),
    [
      [2, 0],
      [1, 0],
    ],
  )
})

test('consul, nacos, and k8s sources resolve control IDs and exclude draining instances from selectable count', async () => {
  const { reportedControlID, serviceImpact } = await import('./telemetry.js')
  assert.equal(reportedControlID({ id: 'pod-1' }, 'k8s'), 'pod-1')
  assert.equal(reportedControlID({ id: 'c-1' }, 'consul'), 'c-1')
  assert.equal(reportedControlID({ id: 'n-1' }, 'nacos'), 'n-1')
  assert.equal(reportedControlID({ id: 's-1' }, 'static'), '')

  const nodes = [
    {
      name: 'gw-1',
      service_controls: [],
      discovery: {
        source: 'k8s',
        available: true,
        services: [
          {
            name: 'orders',
            instances: [
              { id: 'pod-1', control_id: 'pod-1', host: '10.0.0.1', port: 8080, status: 'up' },
              { id: 'pod-2', control_id: 'pod-2', host: '10.0.0.2', port: 8080, status: 'draining' },
            ],
          },
        ],
      },
    },
  ]
  const [svc] = serviceInventory([], nodes).services
  assert.deepEqual([...svc.sources], ['k8s'])
  const [impact] = serviceImpact(nodes, [], { operation: 'instance_offline', instance_id: 'pod-1', service: 'orders' })
  assert.deepEqual([impact.before, impact.after], [1, 0])
})
