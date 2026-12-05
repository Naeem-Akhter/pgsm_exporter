"""Deploy the packed charm on a real Juju model and scrape it.

Needs a Juju controller on Kubernetes (concierge prepare -p microk8s), the
packed charm, and a PostgreSQL with pg_stat_monitor that the cluster can
reach:

    CHARM_PATH=./pgsm-exporter-k8s_amd64.charm \
    PGSM_TEST_DSN=postgres://pgsm_exporter:pgsm_exporter@10.0.0.5:5432/postgres \
    uv run --group integration pytest tests/integration
"""

import os
import platform
import re

import jubilant
import pytest
import requests

APP = "pgsm-exporter-k8s"
IMAGE = "ghcr.io/naeem-akhter/pgsm_exporter:0.7.0"
# Juju schedules on amd64 unless told otherwise; match the host, so the
# test also runs on arm64 machines.
ARCH = {"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[platform.machine()]


@pytest.fixture(scope="module")
def juju():
    with jubilant.temp_model() as juju:
        juju.wait_timeout = 10 * 60
        yield juju


def unit_address(juju: jubilant.Juju) -> str:
    return juju.status().apps[APP].units[f"{APP}/0"].address


def test_deploy_blocks_without_a_database(juju: jubilant.Juju):
    juju.deploy(
        os.environ["CHARM_PATH"],
        APP,
        resources={"exporter-image": IMAGE},
        constraints={"arch": ARCH},
    )
    status = juju.wait(lambda s: jubilant.all_blocked(s, APP))
    assert status.apps[APP].units[f"{APP}/0"].workload_status.message == (
        "set dsn-secret or relate to a PostgreSQL charm (database)"
    )


def test_dsn_secret_makes_it_active(juju: jubilant.Juju):
    secret = juju.add_secret("pgsm-dsn", {"dsn": os.environ["PGSM_TEST_DSN"]})
    juju.grant_secret("pgsm-dsn", APP)
    juju.config(APP, {"dsn-secret": secret, "collectors": "health"})
    status = juju.wait(lambda s: jubilant.all_active(s, APP))
    assert re.fullmatch(r"\d+\.\d+\.\d+", status.apps[APP].version)


def test_metrics(juju: jubilant.Juju):
    body = requests.get(f"http://{unit_address(juju)}:9188/metrics", timeout=10).text
    assert "pg_up 1" in body
    assert "pg_stat_monitor_installed 1" in body
    # The health module from the collectors option.
    assert 'pgsm_exporter_module_enabled{module="health"} 1' in body


def test_bad_config_blocks_and_recovers(juju: jubilant.Juju):
    juju.config(APP, {"collectors": "bogus"})
    status = juju.wait(lambda s: jubilant.all_blocked(s, APP))
    assert (
        status.apps[APP].units[f"{APP}/0"].workload_status.message == "unknown collectors: bogus"
    )
    juju.config(APP, {"collectors": "health"})
    juju.wait(lambda s: jubilant.all_active(s, APP))
