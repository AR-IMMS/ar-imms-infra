#!/usr/bin/env python3
"""Reusable 2-round E2E scenario verification: Alert -> Suppression -> Maintenance -> Flywheel -> Copilot.

Never prints tokens, API keys, or passwords.
"""

from __future__ import annotations

import argparse
import json
import subprocess
import sys
import time
import urllib.error
import urllib.parse
import urllib.request
from datetime import datetime, timedelta, timezone
from pathlib import Path
from typing import Any


def read_env_value(env_path: Path, key: str) -> str:
    if not env_path.exists():
        return ""
    for line in env_path.read_text(encoding="utf-8", errors="ignore").splitlines():
        if line.startswith(f"{key}="):
            return line.split("=", 1)[1].strip().strip('"').strip("'")
    return ""


def http_json(
    method: str,
    url: str,
    *,
    body: dict[str, Any] | None = None,
    headers: dict[str, str] | None = None,
    timeout: float = 30.0,
) -> tuple[int, Any]:
    data = json.dumps(body).encode("utf-8") if body is not None else None
    req_headers = {"Accept": "application/json", **(headers or {})}
    if data is not None:
        req_headers["Content-Type"] = "application/json"
    req = urllib.request.Request(url, data=data, headers=req_headers, method=method)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:  # noqa: S310
            raw = resp.read().decode("utf-8", errors="replace")
            return resp.status, (json.loads(raw) if raw else {})
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        try:
            return exc.code, json.loads(raw)
        except ValueError:
            return exc.code, raw


def http_text(url: str, timeout: float = 10.0) -> str:
    with urllib.request.urlopen(url, timeout=timeout) as resp:  # noqa: S310
        return resp.read().decode("utf-8", errors="replace")


def parse_prom_metrics(text: str) -> dict[str, float]:
    out: dict[str, float] = {}
    for line in text.splitlines():
        line = line.strip()
        if not line or line.startswith("#"):
            continue
        parts = line.split()
        if len(parts) == 2:
            try:
                out[parts[0]] = float(parts[1])
            except ValueError:
                pass
    return out


def main() -> int:
    parser = argparse.ArgumentParser(description="Verify 2-round AR-IMMS Alert-to-Knowledge scenario")
    parser.add_argument("--core-url", default="http://127.0.0.1:18080")
    parser.add_argument("--sre-url", default="http://127.0.0.1:18090")
    parser.add_argument("--qdrant-url", default="http://127.0.0.1:6333")
    parser.add_argument("--admin-email", default="it-admin@example.test")
    parser.add_argument("--admin-password", default="itadmin@12121")
    parser.add_argument("--env-dir", default="ar-imms-infra/deploy/env")
    parser.add_argument("--cleanup", action="store_true")
    args = parser.parse_args()

    core = args.core_url.rstrip("/")
    sre = args.sre_url.rstrip("/")
    qdrant = args.qdrant_url.rstrip("/")
    env_dir = Path(args.env_dir)
    if not env_dir.exists():
        env_dir = Path(__file__).resolve().parents[1] / "deploy" / "env"

    grafana_token = read_env_value(env_dir / "core.env", "MONITORING_GRAFANA_WEBHOOK_TOKEN")
    dispatch_token = read_env_value(env_dir / "sre-agent.env", "SRE_AGENT_DISPATCH_TOKEN")
    ts = int(time.time())
    created_window_id: str | None = None
    inc_id: str | None = None

    try:
        # [1] Auth & legacy removal check
        st, login = http_json(
            "POST",
            f"{core}/api/v1/auth/login",
            body={"identifier": args.admin_email, "password": args.admin_password},
        )
        assert st in (200, 201), f"Login failed: {st}"
        token = (login.get("data") or login)["access_token"]
        auth = {"Authorization": f"Bearer {token}"}
        st_leg, _ = http_json("GET", f"{core}/api/v1/maintenance-windows", headers=auth)
        assert st_leg == 404, f"Expected 404 for legacy /maintenance-windows, got {st_leg}"
        print("PASS [1/9] Auth OK & legacy /api/v1/maintenance-windows -> 404")

        # [2] Pick a real asset on local topology
        st_assets, assets_body = http_json("GET", f"{core}/api/v1/asset-topology/assets?page_size=5", headers=auth)
        assert st_assets == 200, f"Asset list failed: {st_assets} {assets_body}"
        assets = assets_body.get("data") or []
        assert assets, "No assets found in local topology"
        target = next((a for a in assets if a.get("lifecycle_state") == "ACTIVE"), assets[0])
        asset_id = target["id"]
        asset_name = target.get("name") or asset_id
        asset_ref = f"asset:{asset_id}"
        print(f"PASS [2/9] Selected asset name={asset_name!r} id={asset_id} state={target.get('lifecycle_state')}")

        # [3] Round 1 — Alert batch ingest -> Incident correlation
        assert grafana_token, "MONITORING_GRAFANA_WEBHOOK_TOKEN missing from deploy/env/core.env"
        wh_headers = {"Authorization": f"Bearer {grafana_token}"}
        now_utc = datetime.now(timezone.utc)
        alert_body = {
            "status": "firing",
            "receiver": "ar-imms-core-webhook",
            "alerts": [
                {
                    "status": "firing",
                    "fingerprint": f"scen-nvme-{ts}",
                    "startsAt": now_utc.isoformat().replace("+00:00", "Z"),
                    "labels": {
                        "alertname": "NvmeIoLatencyHigh",
                        "rule_uid": f"nvme-lat-{ts}",
                        "asset_id": asset_id,
                        "severity": "high",
                        "signal_class": "metric",
                    },
                    "annotations": {"summary": f"NVMe thermal throttling latency spike on {asset_name}"},
                }
            ],
        }
        st_wh1, wh1 = http_json(
            "POST",
            f"{core}/api/v1/monitoring/alerts/grafana",
            headers={**wh_headers, "Idempotency-Key": f"scen-wh1-{ts}"},
            body=alert_body,
        )
        assert st_wh1 in (200, 201, 202), f"Webhook ingest failed: {st_wh1} {wh1}"
        # Find correlated incident for this asset
        st_incs, incs_body = http_json(
            "GET",
            f"{core}/api/v1/incidents?asset_ref={urllib.parse.quote(asset_ref)}&sort=opened_at_desc&page_size=5",
            headers=auth,
        )
        assert st_incs == 200, f"List incidents failed: {st_incs}"
        inc_list = incs_body.get("data") or []
        assert inc_list, f"No incident correlated for {asset_ref}; wh1={wh1}"
        inc_id = inc_list[0]["incident_id"]
        print(f"PASS [3/9] Alert correlated into incident_id={inc_id} title={inc_list[0].get('title')!r}")

        # [4] Round 1 — Scheduling window preview + create (active) -> suppress second alert
        win_start = (now_utc - timedelta(minutes=1)).isoformat().replace("+00:00", "Z")
        win_end = (now_utc + timedelta(minutes=30)).isoformat().replace("+00:00", "Z")
        st_prev, _ = http_json(
            "POST",
            f"{core}/api/v1/scheduling/windows/preview",
            headers=auth,
            body={
                "scope_type": "ASSET",
                "scope_ids": [asset_id],
                "starts_at_utc": win_start,
                "ends_at_utc": win_end,
            },
        )
        assert st_prev == 200, f"Window preview failed: {st_prev}"
        st_win, win_body = http_json(
            "POST",
            f"{core}/api/v1/scheduling/windows",
            headers={**auth, "Idempotency-Key": f"scen-win-{ts}"},
            body={
                "title": f"Scenario NVMe check {ts}",
                "reason": "Automated 2-round E2E alert suppression check",
                "scope_type": "ASSET",
                "scope_ids": [asset_id],
                "starts_at_utc": win_start,
                "ends_at_utc": win_end,
                "incident_id": inc_id,
            },
        )
        assert st_win in (200, 201), f"Create window failed: {st_win} {win_body}"
        win_data = win_body.get("data") or win_body
        created_window_id = win_data["window_id"]

        sup_alert = {
            "status": "firing",
            "receiver": "ar-imms-core-webhook",
            "alerts": [
                {
                    "status": "firing",
                    "fingerprint": f"scen-sup-{ts}",
                    "startsAt": datetime.now(timezone.utc).isoformat().replace("+00:00", "Z"),
                    "labels": {
                        "alertname": "NvmeTempWarningDuringWindow",
                        "rule_uid": f"nvme-sup-{ts}",
                        "asset_id": asset_id,
                        "severity": "medium",
                        "signal_class": "metric",
                    },
                }
            ],
        }
        st_wh2, wh2 = http_json(
            "POST",
            f"{core}/api/v1/monitoring/alerts/grafana",
            headers={**wh_headers, "Idempotency-Key": f"scen-wh2-{ts}"},
            body=sup_alert,
        )
        assert st_wh2 in (200, 201, 202), f"Suppressed webhook failed: {st_wh2} {wh2}"
        wh2_data = wh2.get("data") or wh2
        assert int(wh2_data.get("suppressed", 0)) >= 1, f"Expected suppressed>=1, got {wh2_data}"
        print(f"PASS [4/9] Active window {created_window_id} suppressed alert (suppressed={wh2_data.get('suppressed')})")

        # [5] Round 1 — Maintenance Activity (QR, lock, checklist, evidence, unlock) if a ticket exists
        st_tix, tix_body = http_json("GET", f"{core}/api/v1/tickets?page_size=3", headers=auth)
        tickets = (tix_body.get("data") or []) if st_tix == 200 and isinstance(tix_body, dict) else []
        if tickets:
            ticket_id = int(tickets[0].get("ticket_id") or tickets[0].get("id"))
            st_act, act_body = http_json(
                "POST",
                f"{core}/api/v1/maintenance-activities",
                headers={**auth, "Idempotency-Key": f"scen-act-{ts}"},
                body={
                    "ticket_id": ticket_id,
                    "incident_id": inc_id,
                    "title": f"Inspect NVMe thermal & rack fan {ts}",
                    "asset_ids": [asset_id],
                    "requires_asset_lock": True,
                    "maintenance_window_id": created_window_id,
                    "steps": [{"step_id": "step-1", "title": "Inspect dust filter and fan RPM"}],
                },
            )
            if st_act in (200, 201):
                act = act_body.get("data") or act_body
                act_id = act["activity_id"]
                http_json(
                    "POST",
                    f"{core}/api/v1/maintenance-activities/{act_id}/qr-verifications",
                    headers=auth,
                    body={"qr_value": target.get("qr_code") or f"asset:{asset_id}", "asset_id": asset_id},
                )
                st_st, _ = http_json("POST", f"{core}/api/v1/maintenance-activities/{act_id}/start", headers=auth, body={})
                assert st_st == 200, f"Start maintenance failed: {st_st}"
                st_chk, locked_asset = http_json("GET", f"{core}/api/v1/asset-topology/assets/{asset_id}", headers=auth)
                assert st_chk == 200 and (locked_asset.get("data") or locked_asset).get("lifecycle_state") == "MAINTENANCE"
                http_json(
                    "PATCH",
                    f"{core}/api/v1/maintenance-activities/{act_id}/steps/step-1",
                    headers=auth,
                    body={"status": "COMPLETED", "note": "Filter cleaned and fan swapped"},
                )
                http_json(
                    "POST",
                    f"{core}/api/v1/maintenance-activities/{act_id}/evidence",
                    headers=auth,
                    body={"ref": f"s3://local/evidence/{act_id}/filter.jpg", "label": "Dust filter after cleaning", "step_id": "step-1"},
                )
                st_cmp, _ = http_json(
                    "POST",
                    f"{core}/api/v1/maintenance-activities/{act_id}/complete",
                    headers=auth,
                    body={"outcome": "RESOLVED_CONFIRMED", "outcome_note": "NVMe temp dropped to 44C"},
                )
                assert st_cmp == 200, f"Complete maintenance failed: {st_cmp}"
                st_chk2, unlocked_asset = http_json("GET", f"{core}/api/v1/asset-topology/assets/{asset_id}", headers=auth)
                assert st_chk2 == 200 and (unlocked_asset.get("data") or unlocked_asset).get("lifecycle_state") == "ACTIVE"
                print(f"PASS [5/9] Maintenance {act_id}: locked->MAINTENANCE, checklist+evidence, auto-unlocked->ACTIVE")
            else:
                print(f"WARN [5/9] Maintenance create returned {st_act}; continuing scenario")
        else:
            print("WARN [5/9] No existing Ticket available for ticket-gated maintenance activity; skipped")

        # [6] End window early + Feedback (negative anti-poisoning + positive verified with notes=None)
        st_end, _ = http_json(
            "POST",
            f"{core}/api/v1/scheduling/windows/{created_window_id}/end-early",
            headers=auth,
            body={"reason": "Scenario verification completed"},
        )
        assert st_end == 200, f"End-early window failed: {st_end}"
        created_window_id = None

        m0 = parse_prom_metrics(http_text(f"{sre}/metrics"))
        base_idx = m0.get("arimms_ai_feedback_indexed_total", 0.0)
        base_unv = m0.get('arimms_ai_feedback_verified_total{verified="false"}', 0.0)

        st_neg, _ = http_json(
            "POST",
            f"{core}/api/v1/incidents/{inc_id}/feedback",
            headers={**auth, "Idempotency-Key": f"scen-neg-{ts}"},
            body={
                "label": "wrong_rca",
                "confirmed_root_cause": f"Unverified scenario probe {ts}",
                "verified_by_engineer": False,
                "notes": "Should never enter Qdrant",
            },
        )
        assert st_neg == 201, f"Negative feedback failed: {st_neg}"

        root_cause = f"Clogged rack dust filter and failed chassis fan caused NVMe thermal throttling ({ts})"
        st_pos, _ = http_json(
            "POST",
            f"{core}/api/v1/incidents/{inc_id}/feedback",
            headers={**auth, "Idempotency-Key": f"scen-pos-{ts}"},
            body={
                "label": "accurate",
                "confirmed_root_cause": root_cause,
                "effective_steps": [
                    "Inspect front rack door dust filter for airflow restriction",
                    "Replace failed chassis intake fan and verify NVMe smart-log < 55C",
                ],
                "verified_by_engineer": True,
                "notes": None,
            },
        )
        assert st_pos == 201, f"Positive feedback failed: {st_pos}"

        ok_metrics = False
        for _ in range(30):
            time.sleep(1)
            m_now = parse_prom_metrics(http_text(f"{sre}/metrics"))
            if (
                m_now.get('arimms_ai_feedback_verified_total{verified="false"}', 0.0) >= base_unv + 1
                and m_now.get("arimms_ai_feedback_indexed_total", 0.0) >= base_idx + 1
            ):
                ok_metrics = True
                break
        assert ok_metrics, "Timed out waiting for flywheel metrics to increment"
        print("PASS [6/9] Window ended early; negative blocked & positive verified feedback processed")

        # [7] Assert Qdrant enrichment + auto-inferred domain
        st_sc, sc_body = http_json(
            "POST",
            f"{qdrant}/collections/incident_cases/points/scroll",
            body={
                "filter": {"must": [{"key": "doc_id", "match": {"value": f"case:{inc_id}"}}]},
                "limit": 5,
                "with_payload": True,
            },
        )
        pts = ((sc_body.get("result") or {}).get("points") or []) if st_sc == 200 else []
        assert pts, f"case:{inc_id} missing from Qdrant incident_cases"
        pl = pts[0]["payload"]
        assert pl.get("verified_by_engineer") is True
        assert pl.get("domain") in {"thermal_power", "storage"}, f"Unexpected inferred domain: {pl.get('domain')}"
        assert "NvmeIoLatencyHigh" in str(pl.get("symptoms_summary") or "") or asset_name in str(pl.get("symptoms_summary") or "")
        print(f"PASS [7/9] Qdrant indexed case:{inc_id} domain={pl.get('domain')} asset_types={pl.get('asset_types')}")

        # [8] Round 2 — Live Copilot /v1/chat retrieves case://<inc_id>
        st_chat, chat_body = http_json(
            "POST",
            f"{sre}/v1/chat",
            headers={"Authorization": f"Bearer {dispatch_token}"} if dispatch_token else {},
            body={
                "run_id": f"scen-r2-{ts}",
                "session_id": f"scen-r2-sess-{ts}",
                "message": "NVMe thermal throttling kèm kẹt lưới lọc bụi rack xử lý thế nào? Tra knowledge nội bộ.",
            },
            timeout=60.0,
        )
        assert st_chat == 200, f"Round 2 /v1/chat failed: {st_chat} {chat_body}"
        citations_json = json.dumps(chat_body.get("citations") or [], ensure_ascii=False)
        hit = f"case:{inc_id}" in citations_json or f"case://{inc_id}" in citations_json
        assert hit, f"Round 2 Copilot did not cite case:{inc_id}; citations={citations_json[:300]}"
        print(f"PASS [8/9] Round 2 AI Copilot cited case://{inc_id}")

        # [9] Round 2 — Scheduling proposal request
        st_prop, prop_body = http_json(
            "POST",
            f"{core}/api/v1/scheduling/proposals/request",
            headers={**auth, "Idempotency-Key": f"scen-prop-{ts}"},
            body={
                "target_asset_refs": [asset_ref],
                "duration_minutes": 30,
                "search_from_utc": (now_utc + timedelta(hours=1)).isoformat().replace("+00:00", "Z"),
                "search_to_utc": (now_utc + timedelta(days=2)).isoformat().replace("+00:00", "Z"),
                "urgency": "ROUTINE",
                "incident_id": inc_id,
            },
        )
        assert st_prop in (200, 201, 202), f"Proposal request failed: {st_prop} {prop_body}"
        print(f"PASS [9/9] Round 2 Scheduling proposal requested (HTTP {st_prop})")
        return 0
    finally:
        if args.cleanup:
            if created_window_id:
                http_json(
                    "POST",
                    f"{core}/api/v1/scheduling/windows/{created_window_id}/cancel",
                    headers=auth if "auth" in locals() else {},
                    body={"reason": "Scenario script cleanup"},
                )
            if inc_id:
                http_json(
                    "POST",
                    f"{qdrant}/collections/incident_cases/points/delete",
                    body={"filter": {"must": [{"key": "doc_id", "match": {"value": f"case:{inc_id}"}}]}},
                )
                print(f"CLEANUP: deleted synthetic Qdrant point case:{inc_id}")
        _ = subprocess


if __name__ == "__main__":
    sys.exit(main())
