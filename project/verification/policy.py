"""Shared policy for local checks, signed evidence and independent release tests."""

import math
import os
import re
import tomllib
from datetime import date, datetime, timezone
from pathlib import Path

import signatures

POLICY = Path(__file__).with_name("performance.toml")
TARGETS = {"linux_arm64", "linux_amd64", "darwin_arm64", "darwin_amd64"}
WORKFLOWS = {
    "new hello", "basic build", "basic test", "basic edit build",
    "web build", "web fresh build", "web lint", "web test", "web JAR to GET",
    "json build", "json fresh build", "json test", "JSON JAR to POST", "JSON warm POST",
}


def require(condition, message):
    if not condition:
        raise ValueError(message)


def stable(tag):
    require(re.fullmatch(r"v\d+\.\d+\.\d+", tag), f"Invalid stable release: {tag}")
    return tag


def positive(value):
    return type(value) in (float, int) and math.isfinite(value) and value > 0


def load(path=POLICY):
    raw = path.read_bytes()
    policy = tomllib.loads(raw.decode())
    stable(policy["reference"])
    require(positive(policy["maximum_regression"]) and policy["maximum_regression"] <= 15,
            "The default regression limit must be at most 15%")
    seen = set()
    for item in policy.get("exception", []):
        key = (item["platform"], stable(item["baseline"]), item["workflow"])
        require(key not in seen and key[0] in TARGETS and key[2] in WORKFLOWS,
                f"Duplicate or invalid exception: {key}")
        seen.add(key)
        require(type(item["expires"]) is date and item["approved_by"].strip()
                and item["reason"].strip() and type(item["issue"]) is int and item["issue"] > 0
                and positive(item["maximum_overhead_ms"]) and positive(item["maximum_regression"]),
                f"Exception needs approval, evidence, expiry and both limits: {key}")
    if seen or policy["reference"] != "v0.4.0":
        # A contributor's verification identity cannot grant an exception.
        approval = path.with_suffix(".toml.sig")
        require(approval.is_file(), "A maintainer must sign the performance policy")
        reviewers = {item["approved_by"] for item in policy.get("exception", [])}
        if policy["reference"] != "v0.4.0":
            reviewers.add(policy["approved_by"])
        require(len(reviewers) == 1, "The whole policy needs a single approver")
        signatures.verify(raw, approval.read_text(), os.environ.get("MOKA_POLICY_SIGNERS", ""),
                          reviewers.pop(), "moka-performance-policy")
    return policy


def baselines(policy, latest):
    return list(dict.fromkeys([stable(latest), policy["reference"]]))


def passes(policy, target, tag, label, base, current):
    require(positive(base) and positive(current), f"Invalid median for {label}")
    if current / base <= 1 + policy["maximum_regression"] / 100:
        return True
    for item in policy.get("exception", []):
        if (item["platform"], item["baseline"], item["workflow"]) != (target, tag, label):
            continue
        if (datetime.now(timezone.utc).date() < item["expires"]
                and current / base <= 1 + item["maximum_regression"] / 100
                and current - base <= item["maximum_overhead_ms"]):
            print(f"EXCEPTION #{item['issue']} for {label} until {item['expires']}: {item['reason']}")
            return True
    return False


def check_results(policy, target, latest, results):
    require(target in TARGETS, "Unknown platform")
    require(set(results) == set(baselines(policy, latest)), "Missing or unexpected baselines")
    for tag, rows in results.items():
        require(set(rows) == WORKFLOWS, f"Incomplete workflow results for {tag}")
        for label, (base, current) in rows.items():
            require(passes(policy, target, tag, label, base, current), f"Regression: {label} vs {tag}")
