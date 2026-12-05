// The compose demo's SLO: 99% of /checkout statements within 252 ms over
// 28 days. The demo's server has finer histogram ranges than the
// default (see compose.yaml), so the edges differ: 0.252174 s is one of
// them. Generates docs/slo/ with `make -C mixin`.
(import 'mixin.libsonnet') + {
  _config+:: {
    pgsmHistogram: { min: 1, max: 10000, buckets: 50 },
    slos: [{
      name: 'checkout-latency',
      selector: 'route="/checkout"',
      threshold: 0.252174,
      target: 0.99,
      labels: { team: 'orders' },
      description: '99% of /checkout statements finish within 252 ms',
    }],
  },
}
