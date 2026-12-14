# 0012 — Third cert source: the operator mints its own

Status: Accepted. Extends [0006](0006-webhook-serving-cert-sources.md).

Date: 2026-12-14

## Context

GitOps tools such as Argo CD render the chart without cluster access. Helm's
`lookup` returns nothing there, so `certSource=helm` generates a new cert on
every render and the webhook config never settles. Clusters without
cert-manager had no source that works under GitOps.

## Decision

Add `webhook.certSource=self`. The chart ships the Secret empty and starts the
manager with `--self-signed-cert`. The manager uses
`open-policy-agent/cert-controller` to mint a CA and serving cert into the
Secret, write the CA into the webhook config's `caBundle`, and renew both
before they expire. Every replica runs the rotator; a replica only rewrites an
invalid cert, and a write race at startup ends in a resourceVersion conflict
and a restart. The webhook server is added once the cert is mounted; until
then evictions fail open ([0004](0004-opt-in-and-safety-refusals.md)).

## Consequences

- No new cluster dependency, and nothing secret in git.
- The GitOps tool must ignore the Secret's `data` and the webhook's `caBundle`.
- The operator needs update rights on its own Secret and webhook config,
  limited by `resourceNames`.
- A first start waits for the kubelet to mount the filled Secret, up to about
  a minute.

## Alternatives considered

- Require cert-manager: one more cluster component for one cert.
- Leader-only rotation: non-leaders would never see their cert become ready.
