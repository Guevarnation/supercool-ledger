# `infra/terraform/`

The authoritative description of the production deployment lives in
[`../../DESIGN.md` §9](../../DESIGN.md) — start there. This directory is the
Terraform realization of that design: **it is the layout, not the live
deployment.** No `terraform apply` has been run; `plan` requires AWS creds
and a configured backend.

## Topology

Internet → WAF → ALB → ECS Fargate (Graviton/ARM64) → Aurora Serverless v2
Postgres, single region, two AZs. See `DESIGN.md` §9 for the why.

## Run order

```
terraform init    # after filling in the S3 backend in versions.tf
terraform plan    # review
terraform apply
```

## Required inputs

| Variable              | What it expects                                                 |
| --------------------- | --------------------------------------------------------------- |
| `container_image`     | Fully qualified image URI, e.g. `123.dkr.ecr.us-east-1.amazonaws.com/supercool-ledger:abc123`. CI publishes this after the ECR push. |
| `acm_certificate_arn` | ARN of an ACM cert in the same region as the ALB, covering the hostname you'll alias at the ALB. |

Everything else has sensible defaults in `variables.tf`.

## Backend

The `backend "s3"` block in `versions.tf` is commented out. Every team has
its own state-bucket and lock-table conventions; fill it in before
`terraform init`. Do not check real backend config into the repo — state
buckets are account-specific.

## What this does not do

- Does not provision ECR, Route53, or the ACM cert — those are stable
  per-account resources that live outside this module.
- Does not wire SNS alarm actions — the CloudWatch alarms are created but
  have no `alarm_actions`. Add `var.alarm_sns_arn` and plumb it through
  when adopting.
- Does not provision a bastion or SSM endpoints for DB access — use
  Session Manager + an ECS `execute-command` session on a task if you need
  ad-hoc psql against Aurora.
