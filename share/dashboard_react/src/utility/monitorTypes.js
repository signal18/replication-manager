// The monitor types present in a cluster, the one list of the Graphs page's "Monitor type" selector
// and of the Configs page's Apps tabs: Databases, Proxies when the cluster has some, then one type
// per app product (its product monitor's word, else its configurator type), each with its members.
//   { value: 'databases' | 'proxies' | 'app:<product>', name, kind: 'databases' | 'proxies' | 'app',
//     configuratorType (an app type's moduleset key, '' none), members: [{ name, value, graphs, app }] }
//   (app: an app member's API object)

// the names of the product monitors (the API gives the plugin's word: redis, rustfs...); a product
// not listed shows its word capitalised
const productNames = {
  clickhouse: 'ClickHouse',
  elasticsearch: 'Elasticsearch',
  manticore: 'Manticore',
  memcached: 'Memcached',
  redis: 'Valkey',
  valkey: 'Valkey',
  rustfs: 'RustFS',
  kafka: 'Kafka',
  rabbitmq: 'RabbitMQ',
  php: 'PHP'
}
export const productName = (p) => productNames[p] || (p ? p.charAt(0).toUpperCase() + p.slice(1) : 'Apps')

export function monitorTypes({ servers, proxies, apps }) {
  const types = [
    {
      value: 'databases',
      name: 'Databases',
      kind: 'databases',
      configuratorType: 'db',
      members: (servers || []).filter((s) => s?.graphiteHost).map((s) => ({ name: s.name || s.host, value: s.graphiteHost }))
    }
  ]
  if ((proxies || []).length > 0) {
    types.push({
      value: 'proxies',
      name: 'Proxies',
      kind: 'proxies',
      configuratorType: 'proxy',
      members: proxies.map((p) => ({ name: p.name || p.id, value: p.id, graphs: p.graphs }))
    })
  }
  const byProduct = {}
  ;(apps || []).forEach((a) => {
    const product = a?.monitor?.product || a?.configuratorType || ''
    if (!product) return // an app probed by its port, no configurator: no type of its own
    const t = (byProduct[product] = byProduct[product] || { configuratorType: '', members: [] })
    t.configuratorType = t.configuratorType || a.configuratorType || ''
    t.members.push({ name: a.name, value: a.name, graphs: a.graphs, app: a })
  })
  Object.keys(byProduct)
    .sort((a, b) => productName(a).localeCompare(productName(b)))
    .forEach((product) => {
      const t = byProduct[product]
      types.push({
        value: `app:${product}`,
        name: productName(product),
        kind: 'app',
        configuratorType: t.configuratorType,
        members: t.members.sort((a, b) => a.name.localeCompare(b.name))
      })
    })
  return types
}
