# Generates the rule files and the dashboard from the mixin. The outputs
# are committed, and CI fails if they are out of date:
#   make -C mixin && git diff --exit-code
JSONNET ?= go run github.com/google/go-jsonnet/cmd/jsonnet@v0.22.0
HEADER  = \# Generated from mixin/ by `make -C mixin`; do not edit.

all: ../docs/alerts.yml ../docs/rules.yml ../deploy/helm/pgsm-exporter/files/alerts.yml ../deploy/helm/pgsm-exporter/files/rules.yml ../docker/grafana/dashboards/pgsm.json \
     ../charm/src/prometheus_alert_rules/pgsm.rules ../charm/src/grafana_dashboards/pgsm.json

../docs/alerts.yml: *.libsonnet
	( echo '$(HEADER)'; $(JSONNET) -S -e 'std.manifestYamlDoc((import "mixin.libsonnet").prometheusAlerts, quote_keys=false)' ) > $@

../docs/rules.yml: *.libsonnet
	( echo '$(HEADER)'; $(JSONNET) -S -e 'std.manifestYamlDoc((import "mixin.libsonnet").prometheusRules, quote_keys=false)' ) > $@

../deploy/helm/pgsm-exporter/files/alerts.yml: ../docs/alerts.yml
	cp $< $@

../deploy/helm/pgsm-exporter/files/rules.yml: ../docs/rules.yml
	cp $< $@

../docker/grafana/dashboards/pgsm.json: *.libsonnet dashboards/pgsm.json
	$(JSONNET) -e '(import "mixin.libsonnet").grafanaDashboards["pgsm.json"]' > $@

# The Juju charm ships the same alerts and dashboard to COS.
../charm/src/prometheus_alert_rules/pgsm.rules: ../docs/alerts.yml
	mkdir -p $(@D) && cp $< $@

../charm/src/grafana_dashboards/pgsm.json: ../docker/grafana/dashboards/pgsm.json
	mkdir -p $(@D) && cp $< $@

.PHONY: all
