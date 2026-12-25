#!/usr/bin/env python3
"""Offline render checks for the accounts path and the Apollo router wiring.

Renders the umbrella chart (temp copy with remote Bitnami/Kong/... dependencies
dropped, so no network, cluster or registry is needed) for each overlay (local,
staging, prod) under two release names, and asserts RENDERED MANIFESTS ONLY. It
says nothing about live behaviour: whether a CNI enforces NetworkPolicy, or
whether DNS and traffic work in a cluster, is not tested here.

Per overlay and release:
  * user-service Service exposes grpc 50053; selector matches its pod labels
  * ticket/venue/attendance ACCOUNTS_GRPC_ADDR is <release>-user-service:50053
  * where NetworkPolicies render: user-service ingress admits ticket, venue and
    attendance on TCP 50053 and each caller's egress admits user-service on 50053
  * apollo-router ConfigMap mounts a supergraph byte-identical to the canonical
    services/apollo-router/supergraph.graphql, and override_subgraph_url maps every
    join__graph subgraph to http://<release>-<service>:<port>/graphql
  * each GraphQL subgraph's ingress admits ONLY this release's apollo-router pods
    on its HTTP port (positive), and denies unrelated pods, other releases' routers
    and wrong ports (negative), evaluated against the rendered policy
  * overlays that disable NetworkPolicy (local) really render none

Usage: infra/scripts/check-accounts-grpc-render.py   (needs helm >= 3.16 and PyYAML)
"""
import json
import pathlib
import re
import shutil
import subprocess
import sys
import tempfile

import yaml

ROOT = pathlib.Path(__file__).resolve().parents[2]
CHART = ROOT / "infra" / "helm"
CANONICAL_SUPERGRAPH = ROOT / "services" / "apollo-router" / "supergraph.graphql"
OVERLAYS = {"local": True, "staging": False, "prod": False}  # name -> expects NO policies
RELEASES = ["ticketing", "shop", "tenant-a"]
NAMESPACE = "ticketing"
CALLERS = ["ticket-service", "venue-service", "attendance-service"]
GRPC_PORT = 50053

# join__graph name -> (service, HTTP port) per the router's override_subgraph_url
# contract. Every active subgraph must be reachable from its same-release router.
SUBGRAPHS = {
    "attendance": ("attendance-service", 3007),
    "auth": ("auth-service", 3000),
    "orders": ("order-service", 8082),
    "payments": ("payment-service", 3002),
    "tickets": ("ticket-service", 3001),
    "users": ("user-service", 3004),
    "venues": ("venue-service", 3003),
}
ROUTER_NETPOL_SUBGRAPHS = SUBGRAPHS

failures = []


def check(cond, msg):
    if not cond:
        failures.append(msg)
        print(f"  FAIL {msg}")


def prepare():
    work = pathlib.Path(tempfile.mkdtemp(prefix="accounts-render-")) / "helm"
    shutil.copytree(CHART, work, ignore=shutil.ignore_patterns("*.tgz", "Chart.lock", "charts/*/charts"))
    chart = yaml.safe_load((work / "Chart.yaml").read_text())
    chart["dependencies"] = [
        d for d in chart.get("dependencies", []) if str(d.get("repository", "")).startswith("file://")
    ]
    (work / "Chart.yaml").write_text(yaml.safe_dump(chart))
    subprocess.run(["helm", "dependency", "build", str(work)], check=True, capture_output=True)
    return work


MESH_APIS = ["policy.linkerd.io/v1beta1/Server", "policy.linkerd.io/v1beta1/ServerAuthorization"]


def _only(obj, allowed, where):
    if not isinstance(obj, dict) or set(obj) - set(allowed):
        extra = sorted(set(obj) - set(allowed)) if isinstance(obj, dict) else type(obj).__name__
        raise Unevaluable(f"{where}: unsupported form {extra} (understood: {sorted(allowed)})")


def validate_policy(doc):
    """Every rendered NetworkPolicy must use only the forms the matchers below
    evaluate; anything else would be silently ignored and could hide a loosened
    or self-cancelling policy, so it fails the run naming the policy.
    Understood: spec.podSelector.matchLabels, policyTypes, ingress/egress rules of
    from/to peers (podSelector / namespaceSelector, each with matchLabels only)
    and ports (int port, optional protocol and endPort). ipBlock is rejected:
    no chart renders one, and a CIDR cannot be judged against pod labels."""
    name = f"NetworkPolicy {doc['metadata']['name']}"
    spec = doc["spec"]
    _only(spec, {"podSelector", "policyTypes", "ingress", "egress"}, f"{name} spec")
    if set(spec.get("policyTypes") or []) - {"Ingress", "Egress"}:
        raise Unevaluable(f"{name} spec.policyTypes: unsupported value {spec['policyTypes']}")

    def selector(sel, where):
        _only(sel, {"matchLabels"}, where)
        if not all(isinstance(k, str) and isinstance(v, str) for k, v in sel.get("matchLabels", {}).items()):
            raise Unevaluable(f"{where}: matchLabels must be string pairs")

    selector(spec.get("podSelector", {}), f"{name} spec.podSelector")
    for direction, peers_key in (("ingress", "from"), ("egress", "to")):
        for i, rule in enumerate(spec.get(direction, [])):
            where = f"{name} spec.{direction}[{i}]"
            _only(rule, {peers_key, "ports"}, where)
            for j, peer in enumerate(rule.get(peers_key, [])):
                _only(peer, {"podSelector", "namespaceSelector"}, f"{where}.{peers_key}[{j}]")
                for kind in peer:
                    selector(peer[kind], f"{where}.{peers_key}[{j}].{kind}")
            for j, prt in enumerate(rule.get("ports", [])):
                _only(prt, {"port", "protocol", "endPort"}, f"{where}.ports[{j}]")
                if "port" in prt and not isinstance(prt["port"], int):
                    raise Unevaluable(f"{where}.ports[{j}]: named port {prt['port']!r} is not supported")
                if prt.get("protocol", "TCP") not in ("TCP", "UDP", "SCTP"):
                    raise Unevaluable(f"{where}.ports[{j}]: unknown protocol {prt['protocol']!r}")


def selects(policy_spec, pod_labels):
    """Does the policy apply to a pod with these labels (empty selector = all)?"""
    return selector_matches(policy_spec.get("podSelector", {}), pod_labels)


def effective_policy(docs, pod_labels):
    """What Kubernetes enforces for a pod: policies are additive, so the pod gets
    the union of the rules of EVERY policy in its namespace that selects it, taking
    a policy's ingress/egress rules only if its effective policy types (see
    policy_types: the Kubernetes default when policyTypes is missing, null or
    empty) include that direction; a rule in any other direction grants nothing. Returns one merged spec for
    ingress_admits / egress_admits_to; a direction nothing covers merges to no
    rules, so named-policy assertions that it IS covered must stay."""
    merged = {"policyTypes": [], "ingress": [], "egress": []}
    for d in docs:
        if d["kind"] != "NetworkPolicy" or d["metadata"].get("namespace", NAMESPACE) != NAMESPACE:
            continue
        if not selects(d["spec"], pod_labels):
            continue
        for direction in ("Ingress", "Egress"):
            if covers(d["spec"], direction):
                merged["policyTypes"].append(direction)
                merged[direction.lower()] += d["spec"].get(direction.lower(), [])
    return merged


def policy_types(policy_spec):
    """Kubernetes defaults policyTypes whenever it is missing, null or empty:
    Ingress always applies, Egress only when the policy has egress rules."""
    if policy_spec.get("policyTypes"):
        return policy_spec["policyTypes"]
    return ["Ingress"] + (["Egress"] if policy_spec.get("egress") else [])


def covers(policy_spec, direction):
    """Egress/Ingress only restrict a pod when the policy's types include them."""
    return direction in policy_types(policy_spec)


def unsafe_peers(spec, direction, port, safe):
    """Judge a merged policy from its selectors, not from sample labels: for every
    rule that covers `port`, every peer must satisfy `safe(podSelector labels)`.
    A rule without peers, a peer without a podSelector (namespaceSelector-only) or
    an unsafe selector is returned as a description."""
    key = "from" if direction == "ingress" else "to"
    bad = []
    for i, rule in enumerate(spec.get(direction, [])):
        if not has_port(rule.get("ports"), port):
            continue
        if not rule.get(key):
            bad.append(f"{direction}[{i}] has no {key} peers")
        for peer in rule.get(key) or []:
            labels = peer.get("podSelector", {}).get("matchLabels") if "podSelector" in peer else None
            if labels is None or not safe(labels):
                bad.append(f"{direction}[{i}] peer {peer}")
    return bad


def render(overlay, release, work, api_versions=(), extra=()):
    cmd = ["helm", "template", release, str(work), "-n", NAMESPACE, "-f", str(work / f"values-{overlay}.yaml")]
    for api in api_versions:
        cmd += ["--api-versions", api]
    out = subprocess.run(cmd + list(extra), capture_output=True, text=True)
    if out.returncode != 0:
        sys.exit(f"helm template failed for {overlay}/{release}:\n{out.stderr}")
    docs = [d for d in yaml.safe_load_all(out.stdout) if d]
    for d in docs:
        if d["kind"] == "NetworkPolicy":
            try:
                validate_policy(d)
            except Unevaluable as e:
                sys.exit(f"{overlay}/{release}: {e}")
    return docs


def named(docs, kind, name):
    return [d for d in docs if d["kind"] == kind and d["metadata"]["name"] == name]


class Unevaluable(Exception):
    """A rendered policy uses a form this checker cannot evaluate safely."""


def has_port(ports, port, protocol="TCP"):
    """Kubernetes port semantics: missing or empty `ports` admits every port; an
    entry's protocol defaults to TCP; an entry without `port` admits every port of
    its protocol; `endPort` makes an inclusive range. A named port cannot be
    resolved from a rendered policy alone, so it is refused rather than guessed."""
    if not ports:
        return True
    for p in ports:
        if p.get("protocol", "TCP") != protocol:
            continue
        lo = p.get("port")
        if lo is None:
            return True
        if isinstance(lo, str):
            raise Unevaluable(f"named port {lo!r} cannot be evaluated from a rendered policy")
        hi = p.get("endPort", lo)
        if int(lo) <= port <= int(hi):
            return True
    return False


def selector_matches(sel, labels):
    if sel.get("matchExpressions"):
        raise Unevaluable("selector matchExpressions cannot be evaluated by this checker")
    return sel.get("matchLabels", {}).items() <= labels.items()


def peer_matches(peer, labels):
    """podSelector peers match by labels (an empty selector matches every pod). A
    namespaceSelector-only peer matches every pod in the selected namespaces, which
    may include the target, so it counts as matching. ipBlock cannot be judged."""
    if "ipBlock" in peer:
        raise Unevaluable("ipBlock peers cannot be evaluated against pod labels")
    sel = peer.get("podSelector")
    if sel is None:
        return "namespaceSelector" in peer
    return selector_matches(sel, labels)


def rule_admits(rule, peers_key, labels, port):
    """One ingress/egress rule: missing or empty from/to admits every peer."""
    peers = rule.get(peers_key)
    return (not peers or any(peer_matches(p, labels) for p in peers)) and has_port(rule.get("ports"), port)


def ingress_admits(policy_spec, src_labels, port):
    """Evaluate a rendered NetworkPolicy ingress as Kubernetes would: some rule
    must admit the source AND the port."""
    return any(rule_admits(r, "from", src_labels, port) for r in policy_spec.get("ingress", []))


def egress_admits_to(policy_spec, dst_labels, port):
    return any(rule_admits(r, "to", dst_labels, port) for r in policy_spec.get("egress", []))


def check_accounts(overlay, release, expect_no_policy, docs):
    user = f"{release}-user-service"
    svc, dep = named(docs, "Service", user), named(docs, "Deployment", user)
    check(len(svc) == 1 and len(dep) == 1, "user-service Service and Deployment render exactly once")
    if not (svc and dep):
        return
    svc, dep = svc[0], dep[0]
    check(any(p["port"] == GRPC_PORT for p in svc["spec"]["ports"]), f"user-service Service exposes {GRPC_PORT}")
    check(svc["spec"]["selector"].items() <= dep["spec"]["template"]["metadata"]["labels"].items(),
          "user-service Service selector matches its pod labels")
    ctr_ports = [p["containerPort"] for c in dep["spec"]["template"]["spec"]["containers"] for p in c.get("ports", [])]
    check(GRPC_PORT in ctr_ports, f"user-service container listens on {GRPC_PORT}")

    for caller in CALLERS:
        d = named(docs, "Deployment", f"{release}-{caller}")
        check(len(d) == 1, f"{caller} Deployment renders")
        if not d:
            continue
        env = [e for c in d[0]["spec"]["template"]["spec"]["containers"] for e in c.get("env", []) if e["name"] == "ACCOUNTS_GRPC_ADDR"]
        check(len(env) == 1, f"{caller} sets ACCOUNTS_GRPC_ADDR exactly once")
        check(bool(env) and env[0].get("value") == f"{user}:{GRPC_PORT}",
              f"{caller} ACCOUNTS_GRPC_ADDR is {user}:{GRPC_PORT} (got {env[0].get('value') if env else None!r})")

    policies = {d["metadata"]["name"]: d["spec"] for d in docs if d["kind"] == "NetworkPolicy"}
    if expect_no_policy:
        check(not policies, "no NetworkPolicy renders in this overlay (disabled by design)")
        return
    user_np = policies.get(user)
    check(user_np is not None, "user-service NetworkPolicy renders")
    if user_np:
        # Judge every policy that selects user-service pods, not just the named one.
        user_np_named, user_np = user_np, effective_policy(docs, dep["spec"]["template"]["metadata"]["labels"])
        check(selects(user_np_named, dep["spec"]["template"]["metadata"]["labels"]), "user-service policy selects its own pods")
        check(covers(user_np_named, "Ingress"), "user-service policy policyTypes include Ingress")
        for caller in CALLERS:
            check(ingress_admits(user_np, {"app.kubernetes.io/name": caller, "app.kubernetes.io/instance": release}, GRPC_PORT),
                  f"user-service ingress admits {caller} on TCP {GRPC_PORT}")
            check(not ingress_admits(user_np, {"app.kubernetes.io/name": caller, "app.kubernetes.io/instance": release}, GRPC_PORT + 1),
                  f"user-service ingress denies {caller} on wrong TCP {GRPC_PORT + 1}")
        # Ingress judged alone, from the selectors themselves (the caller's own egress
        # must not be what saves us): every peer on the gRPC port must pin an expected
        # caller name AND this release. order-service is a legitimate gRPC caller the
        # chart grants on purpose (it is not in CALLERS because it sets no
        # ACCOUNTS_GRPC_ADDR).
        callers_ok = set(CALLERS) | {"order-service"}
        bad = unsafe_peers(user_np, "ingress", GRPC_PORT,
                           lambda l: l.get("app.kubernetes.io/name") in callers_ok and l.get("app.kubernetes.io/instance") == release)
        check(not bad, f"user-service ingress on TCP {GRPC_PORT} admits only this release's expected callers (offending: {bad})")
    for caller in CALLERS:
        np_ = policies.get(f"{release}-{caller}")
        check(np_ is not None, f"{caller} NetworkPolicy renders")
        if np_:
            caller_dep = named(docs, "Deployment", f"{release}-{caller}")
            check(bool(caller_dep) and selects(np_, caller_dep[0]["spec"]["template"]["metadata"]["labels"]),
                  f"{caller} policy selects its own pods")
            check(covers(np_, "Egress"), f"{caller} policy policyTypes include Egress")
            if caller_dep:
                np_ = effective_policy(docs, caller_dep[0]["spec"]["template"]["metadata"]["labels"])
            check(egress_admits_to(np_, {"app.kubernetes.io/name": "user-service", "app.kubernetes.io/instance": release}, GRPC_PORT),
                  f"{caller} egress admits user-service on TCP {GRPC_PORT}")
            # Egress judged alone, from the selectors: a peer on the gRPC port is safe only if
            # it pins this release's instance or pins a name other than user-service.
            bad = unsafe_peers(np_, "egress", GRPC_PORT,
                               lambda l: l.get("app.kubernetes.io/instance") == release
                               or l.get("app.kubernetes.io/name", "user-service") != "user-service")
            check(not bad, f"{caller} egress on TCP {GRPC_PORT} reaches only this release's user-service (offending: {bad})")
            check(not egress_admits_to(np_, {"app.kubernetes.io/name": "user-service", "app.kubernetes.io/instance": release}, GRPC_PORT + 1),
                  f"{caller} egress denies user-service on wrong TCP {GRPC_PORT + 1}")


def check_router(overlay, release, expect_no_policy, docs):
    cm = named(docs, "ConfigMap", f"{release}-apollo-router-config")
    check(len(cm) == 1, "apollo-router ConfigMap renders")
    if not cm:
        return
    data = cm[0]["data"]
    canonical = CANONICAL_SUPERGRAPH.read_text()
    check(data["supergraph.graphql"].strip() == canonical.strip(), "mounted supergraph equals canonical services/apollo-router/supergraph.graphql")
    check("eventIds" in data["supergraph.graphql"], "mounted supergraph has MyAccount.eventIds")
    cfg = yaml.safe_load(data["router.yaml"])
    urls = cfg.get("override_subgraph_url", {})
    graphs = set(re.findall(r'@join__graph\(name: "([^"]+)"', canonical))
    check(graphs == set(SUBGRAPHS), f"supergraph subgraphs {sorted(graphs)} match the checked set {sorted(SUBGRAPHS)}")
    for name, (svc_name, port) in SUBGRAPHS.items():
        want = f"http://{release}-{svc_name}:{port}/graphql"
        check(urls.get(name) == want, f"subgraph {name} URL is {want} (got {urls.get(name)!r})")
    dep = named(docs, "Deployment", f"{release}-apollo-router")
    mounts = [m for c in dep[0]["spec"]["template"]["spec"]["containers"] for m in c.get("volumeMounts", [])] if dep else []
    check(any(m["mountPath"] == "/dist/config/supergraph.graphql" and m.get("subPath") == "supergraph.graphql" for m in mounts),
          "router Deployment mounts supergraph.graphql from the ConfigMap")
    for name, (svc_name, port) in SUBGRAPHS.items():
        check(named(docs, "Service", f"{release}-{svc_name}") != [], f"Service {release}-{svc_name} exists for subgraph {name}")

    policies = {d["metadata"]["name"]: d["spec"] for d in docs if d["kind"] == "NetworkPolicy"}
    if expect_no_policy:
        return
    router = {"app.kubernetes.io/name": "apollo-router", "app.kubernetes.io/instance": release}
    other_router = {"app.kubernetes.io/name": "apollo-router", "app.kubernetes.io/instance": "other"}
    unrelated = {"app.kubernetes.io/name": "redis", "app.kubernetes.io/instance": release}
    router_named = policies.get(f"{release}-apollo-router", {})
    router_dep0 = named(docs, "Deployment", f"{release}-apollo-router")
    router_np = effective_policy(docs, router_dep0[0]["spec"]["template"]["metadata"]["labels"]) if router_dep0 else router_named
    for name, (svc_name, port) in ROUTER_NETPOL_SUBGRAPHS.items():
        np_ = policies.get(f"{release}-{svc_name}")
        check(np_ is not None, f"{svc_name} NetworkPolicy renders")
        if not np_:
            continue
        dep_pods = named(docs, "Deployment", f"{release}-{svc_name}")
        pod_labels = dep_pods[0]["spec"]["template"]["metadata"]["labels"] if dep_pods else {}
        router_dep = named(docs, "Deployment", f"{release}-apollo-router")
        router_pod_labels = router_dep[0]["spec"]["template"]["metadata"]["labels"] if router_dep else {}
        eff = effective_policy(docs, pod_labels)  # judge the union of every policy selecting the pod
        # Selectors must match the labels the pods actually carry.
        check(np_["podSelector"]["matchLabels"].items() <= pod_labels.items(), f"{svc_name} policy podSelector matches its pods' labels")
        check(router_named["podSelector"]["matchLabels"].items() <= router_pod_labels.items(), "router policy podSelector matches router pod labels")
        check(egress_admits_to(router_np, pod_labels, port), f"router egress admits actual {svc_name} pod labels on {port}")
        check(ingress_admits(eff, router_pod_labels, port), f"{svc_name} ingress admits actual router pod labels on {port}")
        check(not egress_admits_to(router_np, unrelated, port), f"router egress to {port} denies an unrelated pod")
        for bad in (port + 1, 22):
            check(not egress_admits_to(router_np, pod_labels, bad),
                  f"router egress denies {svc_name} pods on wrong port {bad}")
        check(ingress_admits(eff, router, port), f"{svc_name} ingress admits same-release router on {port}")
        check(not ingress_admits(eff, other_router, port), f"{svc_name} ingress denies another release's router on {port}")
        check(not ingress_admits(eff, unrelated, port), f"{svc_name} ingress denies an unrelated pod on {port}")
        for bad in (port + 1, 50053, 22):
            check(not ingress_admits(eff, router, bad), f"{svc_name} ingress denies router on wrong port {bad}")
        # exactly one router rule, one peer, one port: no wildcard peer/port, no extra ports
        rules = [r for r in eff.get("ingress", [])
                 if any(p.get("podSelector", {}).get("matchLabels", {}).get("app.kubernetes.io/name") == "apollo-router"
                        for p in r.get("from", []))]
        check(len(rules) == 1 and len(rules[0]["from"]) == 1 and rules[0]["from"][0]["podSelector"]["matchLabels"] == router
              and [(p["protocol"], int(p["port"])) for p in rules[0].get("ports", [])] == [("TCP", port)],
              f"{svc_name} has exactly one router rule: same-release selector, single TCP {port}")
        check(ingress_admits(eff, {"app.kubernetes.io/name": "kong"}, port), f"{svc_name} still admits kong on {port}")
        check("Egress" in np_.get("policyTypes", []) and "Ingress" in np_.get("policyTypes", []),
              f"{svc_name} keeps Ingress+Egress policy types")
    # attendance (the paired rules added last): both sides are same-release scoped
    # and TCP 3007 only; other releases' pods are denied on both rules.
    att_pod = {"app.kubernetes.io/name": "attendance-service", "app.kubernetes.io/instance": release}
    att_dep0 = named(docs, "Deployment", f"{release}-attendance-service")
    att_np = effective_policy(docs, att_dep0[0]["spec"]["template"]["metadata"]["labels"]) if att_dep0 else {}
    check(not egress_admits_to(router_np, {**att_pod, "app.kubernetes.io/instance": "other"}, 3007),
          "router egress denies another release's attendance pods on 3007")
    check(egress_admits_to(router_np, att_pod, 3007), "router egress admits same-release attendance on 3007")
    check(not ingress_admits(att_np, other_router, 3007), "attendance ingress denies another release's router on 3007")
    egress_rules = [r for r in router_np.get("egress", [])
                    if any(p.get("podSelector", {}).get("matchLabels", {}).get("app.kubernetes.io/name") == "attendance-service" for p in r.get("to", []))]
    check(len(egress_rules) == 1 and [(q["protocol"], int(q["port"])) for q in egress_rules[0]["ports"]] == [("TCP", 3007)]
          and egress_rules[0]["to"][0]["podSelector"]["matchLabels"] == att_pod,
          "router has exactly one attendance egress rule: same-release selector, single TCP 3007")


def check_attendance_peers(overlay, release, expect_no_policy, docs):
    """attendance -> ticket-service gRPC 50051 and attendance -> auth-service
    HTTP 3000: the destination the pod is told to dial must be a real Service of
    this release, and both NetworkPolicy sides must allow exactly that flow."""
    att_name = f"{release}-attendance-service"
    att_dep = named(docs, "Deployment", att_name)
    check(len(att_dep) == 1, f"{att_name} Deployment renders exactly once")
    if not att_dep:
        return
    pod = att_dep[0]["spec"]["template"]
    env = {e["name"]: e.get("value") for e in pod["spec"]["containers"][0]["env"]}
    att_labels = pod["metadata"]["labels"]
    peers = {
        # chart, port, env var, expected env value
        "ticket-service": (50051, "TICKET_SERVICE_URL", f"{release}-ticket-service:50051"),
        "auth-service": (3000, "AUTH_SERVICE_URL", f"http://{release}-auth-service:3000"),
    }
    for chart, (port, var, want) in peers.items():
        name = f"{release}-{chart}"
        if overlay != "local":  # local pins ticket-service to a fixed FQDN on purpose
            check(env.get(var) == want, f"{att_name} {var} is {want!r} (got {env.get(var)!r})")
        svc, dep = named(docs, "Service", name), named(docs, "Deployment", name)
        check(len(svc) == 1 and len(dep) == 1, f"{name} Service and Deployment render exactly once")
        if not (svc and dep):
            continue
        check(any(sp["port"] == port for sp in svc[0]["spec"]["ports"]), f"{name} Service exposes {port}")
        dst_labels = dep[0]["spec"]["template"]["metadata"]["labels"]
        pol_dst, pol_att = named(docs, "NetworkPolicy", name), named(docs, "NetworkPolicy", att_name)
        if expect_no_policy:
            check(not pol_dst and not pol_att, f"{overlay}: no NetworkPolicy for {chart}/attendance-service")
            continue
        check(len(pol_dst) == 1 and len(pol_att) == 1, f"{name} and {att_name} NetworkPolicies render once")
        if not (pol_dst and pol_att):
            continue
        # every policy selecting each pod, not just the one named after it
        dst, src = effective_policy(docs, dst_labels), effective_policy(docs, att_labels)
        wrong_port = port + 1
        other_release = {**att_labels, "app.kubernetes.io/instance": f"not-{release}"}
        unrelated = {"app.kubernetes.io/name": "payment-service", "app.kubernetes.io/instance": release}
        other_dst = {**dst_labels, "app.kubernetes.io/instance": f"not-{release}"}
        wrong_dst = {"app.kubernetes.io/name": "payment-service", "app.kubernetes.io/instance": release}

        check(ingress_admits(dst, att_labels, port), f"{name} ingress admits {att_name} on TCP {port}")
        check(egress_admits_to(src, dst_labels, port), f"{att_name} egress admits {name} on TCP {port}")
        # negative controls: nothing wider than the same-release pair on the exact port
        check(not ingress_admits(dst, att_labels, wrong_port), f"{name} ingress refuses attendance on TCP {wrong_port}")
        check(not ingress_admits(dst, other_release, port), f"{name} ingress refuses another release's attendance-service")
        check(not ingress_admits(dst, unrelated, port), f"{name} ingress refuses an unrelated pod on TCP {port}")
        check(not egress_admits_to(src, dst_labels, wrong_port), f"{att_name} egress refuses {name} on TCP {wrong_port}")
        check(not egress_admits_to(src, other_dst, port), f"{att_name} egress refuses another release's {chart}")
        check(not egress_admits_to(src, wrong_dst, port), f"{att_name} egress refuses an unrelated pod on TCP {port}")
        # the old rule was destination-less on the port: it must not survive for 50051
        wide = [r for r in src.get("egress", []) if "to" not in r and has_port(r.get("ports"), port) and port in (50051, 3000)]
        check(not wide, f"{att_name} has no destination-less egress rule on TCP {port}")
        # preserved traffic
        check(egress_admits_to(src, {"app.kubernetes.io/name": "user-service", "app.kubernetes.io/instance": release}, GRPC_PORT),
              f"{att_name} keeps egress to user-service {GRPC_PORT}")
        check(ingress_admits(dst, {"app.kubernetes.io/name": "kong"}, 3001 if chart == "ticket-service" else 3000),
              f"{name} keeps Kong HTTP ingress")


def ident(sa, domain="cluster.local"):
    return f"{sa}.{NAMESPACE}.serviceaccount.identity.linkerd.{domain}"


def check_linkerd_policies(overlay, release, docs):
    """With the Linkerd policy CRDs advertised, each Server must select exactly
    its own release's pods on the right port, and its ServerAuthorization may
    admit only the expected same-release mesh identities. Every identity must be
    the real ServiceAccount a rendered, meshed Deployment runs as."""
    r = release
    sas = {d["metadata"]["name"]: d["metadata"].get("namespace") for d in docs if d["kind"] == "ServiceAccount"}

    def sa_of(chart):
        # The identity a caller really authenticates as is the ServiceAccount its
        # rendered Deployment runs under, not a name the test assumes.
        dep = named(docs, "Deployment", f"{r}-{chart}")
        check(len(dep) == 1, f"{r}-{chart} Deployment renders once")
        return dep[0]["spec"]["template"]["spec"]["serviceAccountName"] if dep else f"MISSING-{chart}"

    # Kong is a remote subchart (stripped offline). Its ServiceAccount is
    # <release>-kong in the pinned 2.48.0 chart (verified from the chart itself).
    kong = f"{r}-kong"
    # chart -> (Server suffix, port, expected callers by ServiceAccount name)
    expected = {
        "ticket-service": ("grpc", "grpc", {sa_of("order-service"), sa_of("attendance-service")}),
        "user-service": ("grpc", "grpc", {sa_of("ticket-service"), sa_of("venue-service"),
                                           sa_of("attendance-service"), sa_of("order-service")}),
        "venue-service": ("grpc", "grpc", {sa_of("order-service"), sa_of("ticket-service")}),
        # auth HTTP callers match its NetworkPolicy: Kong, this release's Apollo
        # Router (subgraph) and attendance-service (user lookup).
        "auth-service": ("http", "http", {kong, sa_of("apollo-router"), sa_of("attendance-service")}),
        "apollo-router": ("http", "http", {kong}),
        # outside the organizer path: only the release-name fix is asserted
        "order-service": ("http", "http", {kong, sa_of("payment-service")}),
        "payment-service": ("http", "http", {kong}),
    }
    unrelated = [sa_of(c) for c in ("payment-service", "expiration-service", "client")]
    meshed = {}
    for d in docs:
        if d["kind"] == "Deployment":
            t = d["spec"]["template"]
            meshed[t["spec"].get("serviceAccountName")] = (t["metadata"].get("annotations") or {}).get("linkerd.io/inject") == "enabled"
    for chart, (suffix, port, callers) in expected.items():
        name = f"{r}-{chart}-{suffix}"
        servers, auths = named(docs, "Server", name), named(docs, "ServerAuthorization", name)
        check(len(servers) == 1 and len(auths) == 1, f"{overlay}/{r}: {name} Server+ServerAuthorization render once")
        if len(servers) != 1 or len(auths) != 1:
            continue
        srv, auth = servers[0], auths[0]
        check(srv["apiVersion"] == "policy.linkerd.io/v1beta1" and auth["apiVersion"] == "policy.linkerd.io/v1beta1",
              f"{name}: policy.linkerd.io/v1beta1")
        check(srv["spec"]["podSelector"]["matchLabels"] == {"app.kubernetes.io/name": chart, "app.kubernetes.io/instance": r},
              f"{name}: Server selects only {chart} pods of release {r}")
        check(srv["spec"]["port"] == port, f"{name}: Server port is {port}")
        check(auth["spec"]["server"]["name"] == name and auth["metadata"]["namespace"] == NAMESPACE,
              f"{name}: ServerAuthorization binds its own Server in {NAMESPACE}")
        check(set(auth["spec"]["client"]) == {"meshTLS"}, f"{name}: only meshTLS clients (no unauthenticated/networks)")
        ids = auth["spec"]["client"]["meshTLS"].get("identities") or []
        check("serviceAccounts" not in auth["spec"]["client"]["meshTLS"], f"{name}: no serviceAccounts wildcard form")
        check(sorted(ids) == sorted(ident(c) for c in callers), f"{name}: identities are exactly {sorted(callers)} (got {ids})")
        check(all("*" not in i for i in ids), f"{name}: no wildcard identity")
        for u in (u for u in unrelated if u not in callers):
            check(ident(u) not in ids, f"{name}: unrelated caller {u} is not admitted")
        check(all(i.split(".")[0].startswith(r + "-") for i in ids), f"{name}: every identity belongs to release {r}")
        if chart in ("ticket-service", "user-service", "venue-service"):
            # a caller identity can only authenticate if that workload is meshed
            for c in callers:
                if c.endswith("-kong"):
                    continue
                check(c in sas and sas[c] == NAMESPACE, f"{name}: caller SA {c} is a rendered ServiceAccount in {NAMESPACE}")
                check(meshed.get(c) is True, f"{name}: caller {c} Deployment is meshed (linkerd.io/inject) so its identity exists")
    # negative: an identity of the other release never appears anywhere
    other = "shop" if r == "ticketing" else "ticketing"
    for d in docs:
        if d["kind"] == "ServerAuthorization":
            for i in d["spec"]["client"]["meshTLS"]["identities"]:
                check(not i.startswith(other + "-"), f"{d['metadata']['name']}: no {other}-release identity ({i})")
    # Injection stays where the organizer path needs it: attendance joins the
    # mesh; auth, apollo and the other web-facing services are not injected here.
    for chart in ("attendance-service", "order-service", "ticket-service", "user-service", "venue-service"):
        check(meshed.get(sa_of(chart)) is True, f"{r}-{chart} is injected")
    for chart in ("auth-service", "apollo-router", "payment-service", "expiration-service", "client"):
        check(meshed.get(sa_of(chart)) is False, f"{r}-{chart} is not injected by the chart")
    # attendance keeps default inbound policy (no Server): Kong scans and the
    # Apollo GraphQL route reach it exactly as before, and its ports are unchanged.
    check(not [d for d in docs if d["kind"] == "Server" and d["spec"]["podSelector"]["matchLabels"].get("app.kubernetes.io/name") == "attendance-service"],
          f"{r}: no Server restricts attendance-service inbound")
    att = named(docs, "Deployment", f"{r}-attendance-service")[0]["spec"]["template"]
    check([p["containerPort"] for p in att["spec"]["containers"][0]["ports"]] == [3007],
          f"{r}: attendance container ports unchanged")
    check(set(att["metadata"]["annotations"]) == {"linkerd.io/inject", "config.linkerd.io/skip-outbound-ports"},
          f"{r}: attendance gets only the inject and skip-outbound-ports annotations")


def check_no_mesh_rendering(overlay, release, work):
    """Without the policy CRDs, or with the mesh switched off, nothing mesh-
    specific renders and nothing breaks."""
    for label, docs in (
        ("no policy CRDs advertised", render(overlay, release, work)),
        ("serviceMesh.enabled=false", render(overlay, release, work, MESH_APIS, ["--set", "global.serviceMesh.enabled=false"])),
    ):
        check(not [d for d in docs if d["kind"] in ("Server", "ServerAuthorization")],
              f"{overlay}/{release} ({label}): no Server/ServerAuthorization")
        if "enabled=false" in label:
            check(not [d for d in docs if d["kind"] == "Deployment"
                       and "linkerd.io/inject" in (d["spec"]["template"]["metadata"].get("annotations") or {})],
                  f"{overlay}/{release} ({label}): no pod is injected")
        att = named(docs, "Deployment", f"{release}-attendance-service")
        check(len(att) == 1, f"{overlay}/{release} ({label}): attendance Deployment still renders")


CP_NS = "linkerd"
PROXY_PORT = 4143
CP_PORTS = {"identity": [8080], "destination": [8086, 8090]}


def ns_labels(ns):
    return {"kubernetes.io/metadata.name": ns}


def pod(ns, labels):
    return {"ns": ns, "labels": labels}


def _peer_hits(peer, policy_ns, target):
    """One NetworkPolicy peer against a pod: podSelector alone means the policy's
    own namespace; namespaceSelector alone any pod there; both together AND."""
    pod_sel, ns_sel = peer.get("podSelector"), peer.get("namespaceSelector")
    if "ipBlock" in peer:
        raise Unevaluable("ipBlock peers cannot be evaluated against pods")
    if pod_sel is None and ns_sel is None:
        return False
    ns_ok = target["ns"] == policy_ns if ns_sel is None else ns_labels(target["ns"]).items() >= ns_sel.get("matchLabels", {}).items()
    pod_ok = True if pod_sel is None else selector_matches(pod_sel, target["labels"])
    return ns_ok and pod_ok


def flow_allowed(policies, src, dst, port):
    """Kubernetes semantics over every rendered policy of every release: a pod
    selected by no policy for a direction is open; otherwise the union of rules
    must admit the peer and port on BOTH the source's egress and the
    destination's ingress."""
    for side, who, other, key, peers_key in (("Egress", src, dst, "egress", "to"), ("Ingress", dst, src, "ingress", "from")):
        selecting = [sp for ns, sp in policies
                     if ns == who["ns"] and who["labels"].items() >= sp["podSelector"].get("matchLabels", {}).items()
                     and side in policy_types(sp)]
        if not selecting:
            continue
        ok = False
        for sp in selecting:
            for rule in sp.get(key, []):
                peers = rule.get(peers_key)
                peer_ok = not peers or any(_peer_hits(p, who["ns"], other) for p in peers)
                port_ok = has_port(rule.get("ports"), port)
                ok = ok or (peer_ok and port_ok)
        if not ok:
            return False
    return True


def check_connectivity(overlay, mesh_on, docs_by_release):
    tag = f"{overlay}/mesh={'on' if mesh_on else 'off'}"
    policies, pods = [], {}
    for rel, docs in docs_by_release.items():
        for d in docs:
            if d["kind"] == "NetworkPolicy":
                policies.append((d["metadata"]["namespace"], d["spec"]))
            if d["kind"] == "Deployment":
                chart = d["spec"]["template"]["metadata"]["labels"]["app.kubernetes.io/name"]
                pods[(rel, chart)] = pod(NAMESPACE, d["spec"]["template"]["metadata"]["labels"])
    cp = {c: pod(CP_NS, {"linkerd.io/control-plane-component": c}) for c in ("identity", "destination", "proxy-injector")}
    cp_evil = {c: pod("evil", {"linkerd.io/control-plane-component": c}) for c in ("identity", "destination")}

    def ok(src, dst, port):
        return flow_allowed(policies, src, dst, port)

    edges = [("attendance-service", "ticket-service", 50051), ("attendance-service", "user-service", 50053),
             ("ticket-service", "user-service", 50053), ("venue-service", "user-service", 50053),
             ("order-service", "ticket-service", 50051)]
    for r in docs_by_release:
        P = lambda c, r=r: pods[(r, c)]
        for a, b, port in edges:
            check(ok(P(a), P(b), port), f"{tag} {r}: {a} -> {b} on {port}")
            check(ok(P(a), P(b), PROXY_PORT) == mesh_on,
                  f"{tag} {r}: {a} -> {b} on proxy port {PROXY_PORT} is {'open' if mesh_on else 'closed'}")
            wrong = 50053 if port == 50051 else 50051
            check(not ok(P(a), P(b), wrong), f"{tag} {r}: {a} -> {b} refused on wrong port {wrong}")
            for o in docs_by_release:
                if o != r:
                    for p in (port, PROXY_PORT):
                        check(not ok(P(a), pods[(o, b)], p), f"{tag}: {r} {a} cannot reach {o} {b} on {p}")
            for p in (port, PROXY_PORT):
                check(not ok(pod("other", P(a)["labels"]), P(b), p), f"{tag} {r}: {a} look-alike in another namespace cannot reach {b} on {p}")
                check(not ok(P(a), pod("other", P(b)["labels"]), p), f"{tag} {r}: {a} cannot reach a {b} look-alike in another namespace on {p}")
        check(ok(P("attendance-service"), P("auth-service"), 3000), f"{tag} {r}: attendance -> auth on 3000")
        for src in ("payment-service", "expiration-service", "client", "auth-service", "apollo-router"):
            for dst, port in (("user-service", 50053), ("ticket-service", 50051)):
                for p in (port, PROXY_PORT):
                    if (r, src) in pods:
                        check(not ok(P(src), P(dst), p), f"{tag} {r}: unrelated {src} cannot reach {dst} on {p}")
        check(not ok(P("venue-service"), P("ticket-service"), 50051), f"{tag} {r}: venue cannot call ticket gRPC")
        # control plane: only the injected pods, only exact namespace + pod + port
        meshed = ("attendance-service", "ticket-service", "user-service", "venue-service", "order-service")
        for c in meshed:
            for comp, ports in CP_PORTS.items():
                for p in ports:
                    check(ok(P(c), cp[comp], p) == mesh_on, f"{tag} {r}: {c} -> linkerd {comp}:{p} is {'open' if mesh_on else 'closed'}")
                for p in {8080, 8086, 8090} - set(ports):
                    check(not ok(P(c), cp[comp], p), f"{tag} {r}: {c} -> linkerd {comp} refused on {p}")
            for p in (8080, 8086, 8090, PROXY_PORT):
                check(not ok(P(c), cp["proxy-injector"], p), f"{tag} {r}: {c} cannot reach other linkerd pods on {p}")
            for comp, ports in CP_PORTS.items():
                for p in ports:
                    check(not ok(P(c), cp_evil[comp], p), f"{tag} {r}: {c} cannot reach a look-alike {comp} in another namespace")
        for u in ("auth-service", "apollo-router", "payment-service", "expiration-service", "client"):
            if (r, u) in pods:
                for comp, ports in CP_PORTS.items():
                    for p in ports:
                        check(not ok(P(u), cp[comp], p), f"{tag} {r}: unmeshed {u} gets no linkerd control-plane egress on {p}")
    if not mesh_on:
        text = json.dumps([sp for _, sp in policies])
        for needle in ("4143", "8080", "8086", "8090", "linkerd"):
            check(needle not in text, f"{tag}: no mesh grant ({needle}) in any rendered NetworkPolicy")


def expect_unevaluable(fn):
    try:
        fn()
    except Unevaluable:
        return True
    return False


def self_test(release, docs, mesh_docs):
    """Regression cases for the matcher and for loosened policies. Pure data: no
    cluster. `docs` is one rendered release (non-local overlay); each case loosens
    a copy of it and the accounts check must report the loosening."""
    import copy

    u = {"app.kubernetes.io/name": "user-service", "app.kubernetes.io/instance": "x"}
    other = {**u, "app.kubernetes.io/instance": "y"}
    cases = [
        ("no ports admits every port", has_port(None, 1) and has_port([], 1)),
        ("port entry without port admits its protocol", has_port([{"protocol": "TCP"}], 50053) and not has_port([{"protocol": "UDP"}], 50053)),
        ("protocol defaults to TCP", has_port([{"port": 50053}], 50053) and not has_port([{"port": 50053, "protocol": "UDP"}], 50053)),
        ("endPort range is inclusive", has_port([{"port": 50000, "endPort": 50100}], 50053) and not has_port([{"port": 50000, "endPort": 50052}], 50053)
         and has_port([{"port": 50053, "endPort": 50053}], 50053)),
        ("named port is refused", expect_unevaluable(lambda: has_port([{"port": "grpc"}], 50053))),
        ("matchExpressions is refused", expect_unevaluable(lambda: peer_matches({"podSelector": {"matchExpressions": [{}]}}, u))),
        ("ipBlock is refused", expect_unevaluable(lambda: peer_matches({"ipBlock": {"cidr": "0.0.0.0/0"}}, u))),
        ("empty podSelector matches every pod", peer_matches({"podSelector": {}}, u)),
        ("namespaceSelector-only peer matches", peer_matches({"namespaceSelector": {}}, u)),
        ("missing/empty to admits every destination", egress_admits_to({"egress": [{"ports": [{"port": 50053}]}]}, u, 50053)
         and egress_admits_to({"egress": [{"to": [], "ports": [{"port": 50053}]}]}, u, 50053)
         and not egress_admits_to({"egress": [{"ports": [{"port": 53}]}]}, u, 50053)),
        ("missing/empty from admits every source", ingress_admits({"ingress": [{"from": []}]}, u, 1)),
        ("peer match + no ports admits every port", egress_admits_to({"egress": [{"to": [{"podSelector": {"matchLabels": {"app.kubernetes.io/name": "user-service"}}}]}]}, other, 50053)),
        ("same peer, only another release's labels, still not matched", not egress_admits_to(
            {"egress": [{"to": [{"podSelector": {"matchLabels": u}}], "ports": [{"port": 50053}]}]}, other, 50053)),
    ]
    for name, ok in cases:
        check(ok, f"self-test matcher: {name}")

    name_only = {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "user-service"}}}
    ticket_only = {"podSelector": {"matchLabels": {"app.kubernetes.io/name": "ticket-service"}}}
    port_forms = {
        "no ports": {},
        "empty ports": {"ports": []},
        "port entry without port": {"ports": [{"protocol": "TCP"}]},
        "endPort range": {"ports": [{"port": 50000, "endPort": 50100}]},
    }
    user, ticket = f"{release}-user-service", f"{release}-ticket-service"

    def mutated(policy_name, direction, rule):
        d = copy.deepcopy(docs)
        spec = next(x for x in d if x["kind"] == "NetworkPolicy" and x["metadata"]["name"] == policy_name)["spec"]
        spec[direction].append(rule)
        return d

    def reports(d, needle):
        saved = list(failures)
        del failures[:]
        import io, contextlib
        with contextlib.redirect_stdout(io.StringIO()):
            check_accounts("self-test", release, False, d)
        found = [f for f in failures if needle in f]
        failures[:] = saved
        return bool(found)

    def policy(d, name):
        return next(x for x in d if x["kind"] == "NetworkPolicy" and x["metadata"]["name"] == name)

    for label, ports in port_forms.items():
        check(reports(mutated(ticket, "egress", {"to": [name_only], **ports}), "egress on TCP 50053 reaches only this release's user-service"),
              f"self-test: ticket-service egress to name-only user-service ({label}) is reported")
        check(reports(mutated(user, "ingress", {"from": [ticket_only], **ports}), "ingress on TCP 50053 admits only this release's expected callers"),
              f"self-test: user-service ingress from name-only ticket-service ({label}) is reported")
    check(reports(mutated(user, "ingress", {"ports": [{"port": GRPC_PORT}]}), "ingress on TCP 50053 admits only this release's expected callers"),
          "self-test: user-service ingress rule without from is reported")
    check(reports(mutated(ticket, "egress", {"ports": [{"port": GRPC_PORT}]}), "egress on TCP 50053 reaches only this release's user-service"),
          "self-test: ticket-service egress rule without to is reported")
    check(expect_unevaluable(lambda: egress_admits_to({"egress": [{"to": [name_only], "ports": [{"port": "grpc"}]}]}, u, GRPC_PORT)),
          "self-test: named port in a policy is refused, not passed")

    def refused(d, name):
        try:
            validate_policy(policy(d, name))
        except Unevaluable as e:
            return name in str(e)
        return False

    # Additive policies: a second policy selecting the same pods must be judged too,
    # and its rules count only in a direction its policyTypes list.
    def extra_policy(selected, direction, peer, types=False):  # False: list just `direction`
        key = "from" if direction == "Ingress" else "to"
        return {"kind": "NetworkPolicy", "metadata": {"name": f"{release}-extra", "namespace": NAMESPACE},
                "spec": {"podSelector": {"matchLabels": {"app.kubernetes.io/name": selected}},
                         **({} if types == "default" else {"policyTypes": [direction] if types is False else types}),
                         direction.lower(): [{key: [peer]}]}}

    d = docs + [extra_policy("ticket-service", "Egress", name_only)]
    check(reports(d, "ticket-service egress on TCP 50053 reaches only this release's user-service"), "self-test: extra policy loosening caller egress is reported")
    d = docs + [extra_policy("user-service", "Ingress", ticket_only)]
    check(reports(d, "user-service ingress on TCP 50053 admits only this release's expected callers"), "self-test: extra policy loosening user-service ingress is reported")
    # Peer selectors outside any sampled label set, in an extra policy, both directions.
    loose = {
        "instance-only": lambda name: {"podSelector": {"matchLabels": {"app.kubernetes.io/instance": "tenant-a"}}},
        "name plus extra label, no instance": lambda name: {"podSelector": {"matchLabels": {"app.kubernetes.io/name": name, "qa": "extra"}}},
        "name only": lambda name: {"podSelector": {"matchLabels": {"app.kubernetes.io/name": name}}},
        "namespaceSelector only": lambda name: {"namespaceSelector": {}},
    }
    for label, peer in loose.items():
        check(reports(docs + [extra_policy("ticket-service", "Egress", peer("user-service"))], "reaches only this release's user-service"),
              f"self-test: extra egress policy with a {label} peer is reported")
        check(reports(docs + [extra_policy("user-service", "Ingress", peer("ticket-service"))], "admits only this release's expected callers"),
              f"self-test: extra ingress policy with a {label} peer is reported")
    # Missing, null and empty policyTypes all default to Ingress (+ Egress when egress rules exist).
    for form, types in (("without", "default"), ("with null", None), ("with empty", [])):
        check(reports(docs + [extra_policy("ticket-service", "Egress", name_only, types=types)], "reaches only this release's user-service"),
              f"self-test: extra egress policy {form} policyTypes still counts")
        check(reports(docs + [extra_policy("user-service", "Ingress", ticket_only, types=types)], "admits only this release's expected callers"),
              f"self-test: extra ingress policy {form} policyTypes still counts")
        d = docs + [extra_policy("ticket-service", "Egress", name_only, types=types)]
        check(not refused(d, f"{release}-extra"), f"self-test: policyTypes {form} is accepted by validation")
    check(covers({"ingress": []}, "Ingress") and not covers({"ingress": []}, "Egress") and covers({"egress": [{}]}, "Egress"),
          "self-test: omitted policyTypes defaults to Ingress, plus Egress when egress rules exist")
    d = copy.deepcopy(docs)
    del policy(d, ticket)["spec"]["policyTypes"]
    check(not reports(d, "policyTypes include Egress"), "self-test: a named policy without policyTypes but with egress rules covers Egress")
    d = copy.deepcopy(docs)
    pol = policy(d, ticket)["spec"]
    del pol["policyTypes"]
    pol.pop("egress")
    check(reports(d, "policyTypes include Egress"), "self-test: a named policy without policyTypes or egress rules does not cover Egress")

    d = docs + [extra_policy("ticket-service", "Egress", name_only, types=["Ingress"])]
    check(reports(d, "this release's") == reports(docs, "this release's"),
          "self-test: a rule in a direction the policy does not list grants nothing")

    # Policy-shape regressions: unsupported forms are refused up front, and a policy
    # that selects nothing or omits a direction from policyTypes is not a restriction.
    expr = [{"key": "app.kubernetes.io/name", "operator": "NotIn", "values": ["ticket-service"]}]
    d = copy.deepcopy(docs)
    policy(d, ticket)["spec"]["podSelector"]["matchExpressions"] = expr
    check(refused(d, ticket), "self-test: matchExpressions beside a policy podSelector is refused")
    check(not refused(docs, ticket), "self-test: the unmodified policy is accepted")

    mesh_docs = copy.deepcopy(mesh_docs)
    peer = next(p for x in mesh_docs if x["kind"] == "NetworkPolicy" for r in x["spec"].get("egress", [])
                for p in r.get("to", []) if "namespaceSelector" in p)
    peer["namespaceSelector"]["matchExpressions"] = [{"key": "kubernetes.io/metadata.name", "operator": "DoesNotExist"}]
    check(any(refused(mesh_docs, x["metadata"]["name"]) for x in mesh_docs if x["kind"] == "NetworkPolicy"),
          "self-test: matchExpressions in a namespaceSelector is refused")

    for label, edit in {"ipBlock peer": lambda sp: sp["egress"].append({"to": [{"ipBlock": {"cidr": "0.0.0.0/0"}}]}),
                        "named port": lambda sp: sp["egress"].append({"ports": [{"port": "grpc"}]}),
                        "unknown rule key": lambda sp: sp["egress"].append({"extra": 1}),
                        "unknown spec key": lambda sp: sp.update(extra=1)}.items():
        d = copy.deepcopy(docs)
        edit(policy(d, ticket)["spec"])
        check(refused(d, ticket), f"self-test: {label} is refused")

    d = copy.deepcopy(docs)
    policy(d, ticket)["spec"]["podSelector"]["matchLabels"] = {"app.kubernetes.io/name": "nothing"}
    check(reports(d, "ticket-service policy selects its own pods"), "self-test: a policy selecting no pods is reported")
    d = copy.deepcopy(docs)
    policy(d, ticket)["spec"]["policyTypes"] = ["Ingress"]
    check(reports(d, "ticket-service policy policyTypes include Egress"), "self-test: policyTypes without Egress is reported")
    d = copy.deepcopy(docs)
    policy(d, user)["spec"]["policyTypes"] = ["Egress"]
    check(reports(d, "user-service policy policyTypes include Ingress"), "self-test: policyTypes without Ingress is reported")


def main():
    work = prepare()
    try:
        self_test("selftest", render("prod", "selftest", work), render("prod", "selftest", work, MESH_APIS))
        for overlay, expect_none in OVERLAYS.items():
            for release in RELEASES:
                print(f"[{overlay} / release {release}]")
                docs = render(overlay, release, work)
                check_accounts(overlay, release, expect_none, docs)
                check_router(overlay, release, expect_none, docs)
                check_attendance_peers(overlay, release, expect_none, docs)
                check_no_mesh_rendering(overlay, release, work)
                if not expect_none:
                    check_linkerd_policies(overlay, release, render(overlay, release, work, MESH_APIS))
        for overlay, expect_none in OVERLAYS.items():
            if expect_none:
                continue
            for mesh_on in (True, False):
                extra = [] if mesh_on else ["--set", "global.serviceMesh.enabled=false"]
                check_connectivity(overlay, mesh_on, {r: render(overlay, r, work, MESH_APIS, extra) for r in RELEASES})
    finally:
        shutil.rmtree(work.parent, ignore_errors=True)
    if failures:
        print(json.dumps({"failed": len(failures)}))
        sys.exit(1)
    print("OK: render checks passed for", ", ".join(OVERLAYS), "x releases", ", ".join(RELEASES))


if __name__ == "__main__":
    main()
