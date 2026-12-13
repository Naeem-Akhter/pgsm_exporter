import json
from pathlib import Path

import ops
import pytest
from ops import testing

from charm import PgsmExporterCharm, relation_dsn

DSN = "postgres://pgsm_exporter:s3cret@db:5432/postgres"


def container(**kw) -> testing.Container:
    exec_ = testing.Exec(
        ["/pgsm_exporter", "--version"], stdout="pgsm_exporter, version 0.6.0 (branch: HEAD)\n"
    )
    return testing.Container("exporter", can_connect=True, execs={exec_}, **kw)


def dsn_secret(dsn: str = DSN, **kw) -> testing.Secret:
    return testing.Secret(tracked_content={"dsn": dsn} if dsn else {"other": "x"}, **kw)


# The charm directory, so the libraries find src/prometheus_alert_rules
# and src/grafana_dashboards.
CHARM_ROOT = Path(__file__).parents[2]


def context() -> testing.Context:
    return testing.Context(PgsmExporterCharm, charm_root=CHARM_ROOT)


def run(state: testing.State, event=None) -> testing.State:
    ctx = context()
    return ctx.run(event or ctx.on.config_changed(), state)


def service(out: testing.State) -> dict:
    return out.get_container("exporter").plan.to_dict()["services"]["pgsm-exporter"]


def test_blocked_without_a_database():
    out = run(testing.State(containers={container()}))
    assert out.unit_status == ops.BlockedStatus(
        "set dsn-secret or relate to a PostgreSQL charm (database)"
    )
    assert "services" not in out.get_container("exporter").plan.to_dict()


def test_waiting_for_container():
    out = run(testing.State(containers={testing.Container("exporter", can_connect=False)}))
    assert out.unit_status == ops.WaitingStatus("waiting for the exporter container")


def test_dsn_secret_starts_the_exporter():
    secret = dsn_secret()
    out = run(
        testing.State(
            containers={container()},
            secrets={secret},
            config={
                "dsn-secret": secret.id,
                "top-n": 20,
                "collectors": "health, activity",
                "mcp": True,
            },
        )
    )
    svc = service(out)
    assert svc["environment"] == {"PGSM_EXPORTER_DSN": DSN}
    # The DSN, with its password, is never on the command line.
    assert "s3cret" not in svc["command"]
    assert svc["command"] == (
        "/pgsm_exporter --web.listen-address=:9188 --pgsm.top-n=20 --web.query-api=true "
        "--web.mcp --collector.activity --collector.health"
    )
    assert (
        out.get_container("exporter").service_statuses["pgsm-exporter"]
        == ops.pebble.ServiceStatus.ACTIVE
    )
    assert out.unit_status == ops.ActiveStatus()
    assert out.workload_version == "0.6.0"
    assert out.opened_ports == {testing.TCPPort(9188)}


def test_group_by_is_passed_in_the_environment():
    secret = dsn_secret()
    out = run(
        testing.State(
            containers={container()},
            secrets={secret},
            config={"dsn-secret": secret.id, "group-by": "application_name,comment.route"},
        )
    )
    assert (
        service(out)["environment"]["PGSM_EXPORTER_GROUP_BY"] == "application_name,comment.route"
    )


def test_compare_by_is_passed_in_the_environment():
    secret = dsn_secret()
    out = run(
        testing.State(
            containers={container()},
            secrets={secret},
            config={"dsn-secret": secret.id, "compare-by": "comment.release"},
        )
    )
    assert out.unit_status == ops.ActiveStatus()
    assert service(out)["environment"]["PGSM_EXPORTER_COMPARE_BY"] == "comment.release"


def test_compare_by_unset_leaves_the_environment_alone():
    secret = dsn_secret()
    out = run(
        testing.State(containers={container()}, secrets={secret}, config={"dsn-secret": secret.id})
    )
    assert "PGSM_EXPORTER_COMPARE_BY" not in service(out)["environment"]


BAD_COMPARE_BY = "compare-by must be application_name or comment.<key>, e.g. comment.release"


@pytest.mark.parametrize(
    ("config", "secret_kw", "status"),
    [
        ({"compare-by": "release"}, {}, BAD_COMPARE_BY),
        ({"compare-by": "comment.traceparent"}, {}, BAD_COMPARE_BY),
        ({"compare-by": "comment.route,comment.release"}, {}, BAD_COMPARE_BY),
        ({"collectors": "health,locks"}, {}, "unknown collectors: locks"),
        ({"top-n": 0}, {}, "top-n must be at least 1"),
        ({}, {"dsn": ""}, 'dsn-secret has no "dsn" key'),
    ],
)
def test_bad_config_blocks(config, secret_kw, status):
    secret = dsn_secret(**secret_kw)
    out = run(
        testing.State(
            containers={container()}, secrets={secret}, config={"dsn-secret": secret.id, **config}
        )
    )
    assert out.unit_status == ops.BlockedStatus(status)


def test_unreadable_secret_blocks():
    # A well-formed ID of a secret this app was not granted.
    out = run(
        testing.State(
            containers={container()}, config={"dsn-secret": "secret:d0m1j3n8k2n6s7q0r9t0"}
        )
    )
    assert out.unit_status == ops.BlockedStatus(
        "cannot read dsn-secret: check the ID and run juju grant-secret"
    )


def test_bad_config_stops_a_running_exporter():
    secret = dsn_secret()
    state = testing.State(
        containers={container()}, secrets={secret}, config={"dsn-secret": secret.id}
    )
    running = run(state)
    out = run(
        testing.State(
            containers={running.get_container("exporter")},
            secrets={secret},
            config={"dsn-secret": secret.id, "collectors": "bogus"},
        )
    )
    assert (
        out.get_container("exporter").service_statuses["pgsm-exporter"]
        == ops.pebble.ServiceStatus.INACTIVE
    )


def test_database_relation():
    rel = testing.Relation(
        "database",
        remote_app_name="postgresql-k8s",
        remote_app_data={
            "username": "relation-7",
            "password": "p@ss:/word",
            "endpoints": "postgresql-k8s-primary.db.svc:5432,replica:5432",
            "database": "postgres",
        },
    )
    out = run(testing.State(containers={container()}, relations={rel}))
    assert service(out)["environment"]["PGSM_EXPORTER_DSN"] == (
        "postgresql://relation-7:p%40ss%3A%2Fword@postgresql-k8s-primary.db.svc:5432/postgres"
        "?application_name=pgsm_exporter"
    )


def test_database_relation_requests_the_stats_role():
    rel = testing.Relation("database", remote_app_name="postgresql-k8s")
    ctx = context()
    out = ctx.run(
        ctx.on.relation_created(rel),
        testing.State(leader=True, containers={container()}, relations={rel}),
    )
    # The charm asks for the statistics role and nothing more.
    local = out.get_relation(rel.id).local_app_data
    assert local["database"] == "postgres"
    assert local["extra-user-roles"] == "pg_read_all_stats"


def test_relation_without_credentials_waits():
    rel = testing.Relation("database", remote_app_name="postgresql-k8s")
    out = run(testing.State(containers={container()}, relations={rel}))
    assert out.unit_status == ops.BlockedStatus("waiting for database credentials")


def test_secret_wins_over_relation():
    secret = dsn_secret()
    rel = testing.Relation(
        "database",
        remote_app_data={
            "username": "u",
            "password": "p",
            "endpoints": "h:5432",
            "database": "postgres",
        },
    )
    out = run(
        testing.State(
            containers={container()},
            secrets={secret},
            relations={rel},
            config={"dsn-secret": secret.id},
        )
    )
    assert service(out)["environment"]["PGSM_EXPORTER_DSN"] == DSN


def test_metrics_endpoint_publishes_scrape_job_and_alerts():
    rel = testing.Relation("metrics-endpoint", remote_app_name="prometheus-k8s")
    secret = dsn_secret()
    ctx = context()
    out = ctx.run(
        ctx.on.relation_joined(rel, remote_unit=0),
        testing.State(
            leader=True,
            containers={container()},
            secrets={secret},
            relations={rel},
            config={"dsn-secret": secret.id},
        ),
    )
    data = out.get_relation(rel.id).local_app_data
    jobs = json.loads(data["scrape_jobs"])
    assert jobs[0]["static_configs"][0]["targets"] == ["*:9188"]
    groups = json.loads(data["alert_rules"])["groups"]
    alerts = {r["alert"] for g in groups for r in g["rules"]}
    assert {"PgsmExporterPostgresDown", "PgStatMonitorMissedBuckets"} <= alerts, alerts


def test_grafana_dashboard_is_published():
    rel = testing.Relation("grafana-dashboard", remote_app_name="grafana-k8s")
    ctx = context()
    out = ctx.run(
        ctx.on.relation_created(rel),
        testing.State(leader=True, containers={container()}, relations={rel}),
    )
    templates = json.loads(out.get_relation(rel.id).local_app_data["dashboards"])["templates"]
    assert any("pgsm" in name for name in templates), templates


def test_relation_dsn_defaults():
    assert relation_dsn({"username": "u", "password": "p", "endpoints": "h:1"}) == (
        "postgresql://u:p@h:1/postgres?application_name=pgsm_exporter"
    )


def test_mcp_flag_only_when_enabled():
    secret = dsn_secret()
    out = run(
        testing.State(containers={container()}, secrets={secret}, config={"dsn-secret": secret.id})
    )
    # Images before 0.6.0 reject --web.mcp, so it is absent by default.
    assert "--web.mcp" not in service(out)["command"]


def test_failed_start_blocks_instead_of_erroring(monkeypatch):
    def replan(self):
        raise ops.pebble.ChangeError("exited quickly with code 2", None)

    monkeypatch.setattr(ops.Container, "replan", replan)
    secret = dsn_secret()
    out = run(
        testing.State(containers={container()}, secrets={secret}, config={"dsn-secret": secret.id})
    )
    assert out.unit_status == ops.BlockedStatus(
        "exporter failed to start; check the image version and its log"
    )
