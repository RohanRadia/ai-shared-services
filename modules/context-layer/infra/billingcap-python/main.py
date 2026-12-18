"""Disable billing on this project when actual spend meets the budget.

Triggered by Cloud Billing budget Pub/Sub notifications. Only unlinks
billing when costAmount >= budgetAmount and dry-run is off. The live
budget is a £35 after-credits cap. the owner decided on 2026-11-22 at
15:30 GMT that, until the Option C Go stop-spend switch is adopted,
this function is alerts-only (BILLING_CAP_DRY_RUN=true) and must not
unlink billing.

Every decision is logged at WARNING so it shows up in Cloud Logging
(the functions framework already configures the root logger, which
makes basicConfig at INFO a no-op, and INFO lines were previously
invisible). The line always includes cost, threshold and action.
"""
from __future__ import annotations

import base64
import json
import logging
import os
import sys

import functions_framework
from cloudevents.http import CloudEvent
from google.cloud import billing_v1

logger = logging.getLogger("billing-cap")
logger.setLevel(logging.WARNING)
if not logger.handlers:
    _handler = logging.StreamHandler(sys.stderr)
    _handler.setLevel(logging.WARNING)
    _handler.setFormatter(logging.Formatter("%(message)s"))
    logger.addHandler(_handler)
logger.propagate = True

PROJECT_ID = os.environ.get("GCP_PROJECT_ID") or os.environ.get("GOOGLE_CLOUD_PROJECT")


def _env_dry_run() -> bool:
    return os.environ.get("BILLING_CAP_DRY_RUN", "").strip().lower() in {"1", "true", "yes", "on"}


def _as_bool(value) -> bool:
    if isinstance(value, bool):
        return value
    if isinstance(value, str):
        return value.strip().lower() in {"1", "true", "yes", "on"}
    return bool(value)


def _is_dry_run(notification: dict) -> bool:
    # A per-message dryRun flag lets us rehearse an over-budget event
    # A per-message flag still works; the live default is env=true (alerts-only).
    return _env_dry_run() or _as_bool(notification.get("dryRun", notification.get("dry_run", False)))


def _decode_budget_notification(cloud_event: CloudEvent) -> dict:
    data = cloud_event.data or {}
    message = data.get("message", data)
    raw = message.get("data")
    if not raw:
        # Allow attributes-only / already-decoded test payloads.
        if isinstance(data, dict) and ("costAmount" in data or "budgetAmount" in data):
            return data
        return {}
    if isinstance(raw, bytes):
        payload = raw
    else:
        payload = base64.b64decode(raw)
    return json.loads(payload.decode("utf-8"))


def _log_decision(name, cost, budget, currency, dry_run, action: str) -> None:
    # Security Reviewer RT-09 / the owner: a Cloud Logging WARNING line that includes
    # cost, threshold and action. Cloud Run only assigns severity when the
    # line is structured JSON; a plain text print lands in stderr with no
    # severity (the previous INFO lines were invisible for the same reason).
    msg = (
        f"Budget decision name={name} cost={cost} threshold={budget} "
        f"currency={currency} dry_run={str(dry_run).lower()} action={action}"
    )
    sys.stdout.write(json.dumps({"severity": "WARNING", "message": msg}) + "\n")
    sys.stdout.flush()


def _disable_billing(project_id: str) -> None:
    client = billing_v1.CloudBillingClient()
    name = f"projects/{project_id}"
    info = client.get_project_billing_info(name=name)
    if not info.billing_enabled:
        logger.warning("Billing already disabled for %s", project_id)
        return
    # Passing an empty billing_account_name unlinks the project from its
    # billing account, which stops further charges. Data is retained.
    updated = client.update_project_billing_info(
        name=name,
        project_billing_info=billing_v1.ProjectBillingInfo(billing_account_name=""),
    )
    logger.warning(
        "Disabled billing for %s (billing_enabled=%s)",
        project_id,
        updated.billing_enabled,
    )


@functions_framework.cloud_event
def stop_billing(cloud_event: CloudEvent) -> None:
    if not PROJECT_ID:
        raise RuntimeError("GCP_PROJECT_ID / GOOGLE_CLOUD_PROJECT is not set")

    notification = _decode_budget_notification(cloud_event)
    cost = float(notification.get("costAmount") or 0)
    budget = float(notification.get("budgetAmount") or 0)
    currency = notification.get("currencyCode", "")
    name = notification.get("budgetDisplayName", "")
    dry_run = _is_dry_run(notification)

    if budget <= 0:
        _log_decision(name, cost, budget, currency, dry_run, "ignore_no_budget")
        return
    if cost < budget:
        _log_decision(name, cost, budget, currency, dry_run, "leave_enabled")
        return
    if dry_run:
        _log_decision(name, cost, budget, currency, dry_run, "would_unlink")
        return

    _log_decision(name, cost, budget, currency, dry_run, "unlink")
    _disable_billing(PROJECT_ID)
