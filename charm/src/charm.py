#!/usr/bin/env python3
"""Kubernetes charm for pgsm_exporter, a Prometheus exporter for pg_stat_monitor."""

from __future__ import annotations

import logging
import re
import shlex
from urllib.parse import quote

import ops
from charms.data_platform_libs.v0.data_interfaces import DatabaseRequires
from charms.grafana_k8s.v0.grafana_dashboard import GrafanaDashboardProvider
from charms.prometheus_k8s.v0.prometheus_scrape import MetricsEndpointProvider

logger = logging.getLogger(__name__)

CONTAINER = "exporter"
SERVICE = "pgsm-exporter"
PORT = 9188
BINARY = "/pgsm_exporter"
# Optional modules the exporter accepts as --collector.<name>.
# What --pgsm.compare-by accepts: application_name, or comment.<key> with
# a label-like key that is not reserved (__*) and not per-request.
COMPARE_BY = re.compile(
    r"application_name|comment\.(?!__|traceparent$|tracestate$)[A-Za-z_][A-Za-z0-9_]*"
)
MODULES = ("activity", "wait_sampling", "pg_stat_statements", "health")
# The exporter needs to read every role's statistics, and nothing more.
STATS_ROLE = "pg_read_all_stats"


class ConfigError(Exception):
    """The charm's configuration cannot be used; the message says why."""


class PgsmExporterCharm(ops.CharmBase):
    """Run pgsm_exporter in a sidecar container and wire it into COS."""

    def __init__(self, framework: ops.Framework):
        super().__init__(framework)
        self.container = self.unit.get_container(CONTAINER)
        # Set when Pebble could not start the exporter in this hook.
        self._start_error: str | None = None

        self.database = DatabaseRequires(
            self,
            relation_name="database",
            database_name="postgres",
            extra_user_roles=STATS_ROLE,
        )
        self.metrics = MetricsEndpointProvider(
            self,
            relation_name="metrics-endpoint",
            jobs=[{"static_configs": [{"targets": [f"*:{PORT}"]}]}],
            alert_rules_path="./src/prometheus_alert_rules",
        )
        self.dashboards = GrafanaDashboardProvider(
            self,
            relation_name="grafana-dashboard",
            dashboards_path="./src/grafana_dashboards",
        )

        for event in (
            self.on[CONTAINER].pebble_ready,
            self.on.config_changed,
            self.on.secret_changed,
            self.on.upgrade_charm,
            self.database.on.database_created,
            self.database.on.endpoints_changed,
            self.on["database"].relation_broken,
        ):
            framework.observe(event, self._reconcile)
        framework.observe(self.on.collect_unit_status, self._on_collect_status)

    # Reconciliation: whatever happened, derive the desired Pebble layer
    # from the current config, secret and relation, and apply it.

    def _reconcile(self, _: ops.EventBase) -> None:
        self.unit.set_ports(PORT)
        if not self.container.can_connect():
            return  # pebble-ready will come
        try:
            layer = self._layer()
        except ConfigError as e:
            logger.info("not starting the exporter: %s", e)
            if SERVICE in self.container.get_plan().services:
                self.container.stop(SERVICE)
            return
        self.container.add_layer(SERVICE, layer, combine=True)
        try:
            self.container.replan()
        except ops.pebble.ChangeError as e:
            # The exporter exited at once, typically on a flag the image does
            # not know or a malformed DSN. Pebble keeps retrying; report it
            # instead of failing the hook.
            logger.error("the exporter failed to start: %s", e.err)
            self._start_error = "exporter failed to start; check the image version and its log"
            return
        self._set_workload_version()

    def _on_collect_status(self, event: ops.CollectStatusEvent) -> None:
        if not self.container.can_connect():
            event.add_status(ops.WaitingStatus("waiting for the exporter container"))
            return
        try:
            self._layer()
        except ConfigError as e:
            event.add_status(ops.BlockedStatus(str(e)))
            return
        if self._start_error:
            event.add_status(ops.BlockedStatus(self._start_error))
            return
        service = self.container.get_services(SERVICE).get(SERVICE)
        if service is None or not service.is_running():
            event.add_status(ops.MaintenanceStatus("starting the exporter"))
            return
        event.add_status(ops.ActiveStatus())

    # The desired state.

    def _layer(self) -> ops.pebble.LayerDict:
        """Return the Pebble layer for the current configuration.

        Raises ConfigError when the configuration cannot be used.
        """
        dsn = self._dsn()
        env = {"PGSM_EXPORTER_DSN": dsn}
        group_by = str(self.config.get("group-by", "")).strip()
        if group_by:
            env["PGSM_EXPORTER_GROUP_BY"] = group_by
        compare_by = str(self.config.get("compare-by", "")).strip()
        if compare_by:
            # Checked here so a typo blocks the unit instead of crash-looping
            # the exporter, which rejects the same values.
            if not COMPARE_BY.fullmatch(compare_by):
                raise ConfigError(
                    "compare-by must be application_name or comment.<key>, e.g. comment.release"
                )
            env["PGSM_EXPORTER_COMPARE_BY"] = compare_by
        return {
            "summary": "pgsm_exporter",
            "services": {
                SERVICE: {
                    "override": "replace",
                    "summary": "Prometheus exporter for pg_stat_monitor",
                    "command": shlex.join([BINARY, *self._args()]),
                    "startup": "enabled",
                    "environment": env,
                }
            },
            "checks": {
                "exporter-alive": {
                    "override": "replace",
                    "level": "alive",
                    "period": "30s",
                    "http": {"url": f"http://localhost:{PORT}/-/healthy"},
                }
            },
        }

    def _args(self) -> list[str]:
        top_n = int(self.config.get("top-n", 50))
        if top_n < 1:
            raise ConfigError("top-n must be at least 1")
        args = [
            f"--web.listen-address=:{PORT}",
            f"--pgsm.top-n={top_n}",
            f"--web.query-api={str(bool(self.config.get('query-api', True))).lower()}",
        ]
        # Only when on: images before 0.6.0 do not know the flag.
        if self.config.get("mcp", False):
            args.append("--web.mcp")
        names = [n.strip() for n in str(self.config.get("collectors", "")).split(",") if n.strip()]
        if unknown := sorted(set(names) - set(MODULES)):
            raise ConfigError(f"unknown collectors: {', '.join(unknown)}")
        args += [f"--collector.{n}" for n in sorted(set(names))]
        return args

    def _dsn(self) -> str:
        """Return the DSN from dsn-secret, else from the database relation."""
        secret_id = self.config.get("dsn-secret")
        if secret_id:
            try:
                content = self.model.get_secret(id=str(secret_id)).get_content(refresh=True)
            except (ops.SecretNotFoundError, ops.ModelError):
                raise ConfigError(
                    "cannot read dsn-secret: check the ID and run juju grant-secret"
                ) from None
            dsn = content.get("dsn", "")
            if not dsn:
                raise ConfigError('dsn-secret has no "dsn" key')
            return dsn

        for data in self.database.fetch_relation_data().values():
            if data.get("username") and data.get("password") and data.get("endpoints"):
                return relation_dsn(data)
        if self.model.get_relation("database"):
            raise ConfigError("waiting for database credentials")
        raise ConfigError("set dsn-secret or relate to a PostgreSQL charm (database)")

    def _set_workload_version(self) -> None:
        try:
            out, _ = self.container.exec([BINARY, "--version"]).wait_output()
        except (ops.pebble.APIError, ops.pebble.ExecError) as e:
            logger.debug("cannot read the exporter version: %s", e)
            return
        if m := re.search(r"version (\S+)", out):
            self.unit.set_workload_version(m.group(1))


def relation_dsn(data: dict[str, str]) -> str:
    """Build a DSN from postgresql_client relation data.

    endpoints is a comma-separated list of host:port; the first one is the
    primary. Credentials are URL-encoded, as passwords may contain any
    character.
    """
    endpoint = data["endpoints"].split(",")[0].strip()
    user = quote(data["username"], safe="")
    password = quote(data["password"], safe="")
    database = quote(data.get("database") or "postgres", safe="")
    return f"postgresql://{user}:{password}@{endpoint}/{database}?application_name=pgsm_exporter"


if __name__ == "__main__":  # pragma: nocover
    ops.main(PgsmExporterCharm)
