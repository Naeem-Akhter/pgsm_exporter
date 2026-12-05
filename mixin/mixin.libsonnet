// pgsm_exporter monitoring mixin: alerts, recording rules and a Grafana
// dashboard. Override _config to fit your labels, e.g.
//
//   (import 'mixin.libsonnet') + { _config+:: { pgsmSelector: 'job="pgsm"' } }
(import 'config.libsonnet') +
(import 'alerts.libsonnet') +
(import 'rules.libsonnet') +
(import 'slos.libsonnet') +
(import 'dashboards.libsonnet')
