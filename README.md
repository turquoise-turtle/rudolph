# Rudolph

## About this fork

This is a fork of [airbnb/rudolph](https://github.com/airbnb/rudolph), maintained separately. It is not a drop-in update of Airbnb's release: the sync protocol, the infrastructure and the CLI have all changed.

What's different:

- **Santa 2026.8 or newer.** Rudolph speaks the public sync protocol of Santa 2026.8 and 2026.9 (2026.10 and 2026.11 work too: the sync protocol is unchanged since 2026.9). Older Santa releases cannot sync, except 2025.12 on macOS 13 Macs, for basic sync only. Every Mac also needs a sync token, which Santa sends as a header (`SyncExtraHeaders`). See [configuring Santa](docs/configuring-santa.md).
- **Input handling.** The sync handlers refuse malformed, oversized or forged requests before doing any work: bodies over 6 MiB after decompression and uploads with more than 10,000 array elements or 200,000 JSON values (413), null bodies (400), and forged rule download cursors (400 or 409). Executions whose file hash is not a SHA-256 are dropped rather than stored. See [the sync protocol](docs/sync.md).
- **Terminal escapes.** The CLI prints control, bidirectional, zero-width and other invisible characters as visible escapes when it shows values that Macs report or that are stored in the tables, so a crafted file name or path cannot change what an operator sees. Group names cannot contain invisible format characters.
- **Upgrade steps.** The Terraform configuration and the Lambda handlers have changed in many ways, including least-privilege IAM, a separate events table, an audit trail and fleet health. [Upgrading an Existing Deployment](docs/deploy.md#upgrading-an-existing-deployment) describes each change as a numbered step.

Moving an existing Airbnb deployment over:

1. **Upgrade your Macs to Santa 2026.8 or newer first.** Older releases cannot sync with this fork.
2. **Switch your checkout to this fork**, either with `git remote set-url origin https://github.com/turquoise-turtle/rudolph.git` and a fetch, or with a new clone. Keep your environment directory under `deployments/environments/` and its Terraform state.
3. **Work through [Upgrading an Existing Deployment](docs/deploy.md#upgrading-an-existing-deployment) in order, from step 0.** Always deploy code and infrastructure together with `make deploy`. Push the sync token's configuration profile to your Macs only after the new build is deployed: Macs keep enforcing their rules but cannot sync until they have it.
4. **Check the deployment** with the [smoke test](docs/smoke-test.md).

Rudolph is the control server counterpart of [Santa](https://github.com/northpolesec/santa), and is used to rapidly deploy configurations to Santa agents.

Rudolph is built in Amazon Web Services, and utilizes exclusively serverless components to reduce operational burden. It is designed to be fast, easy-to-use, low-maintenance, and cost-conscious.

## Who is Rudolph For?
Rudolph is built for teams interested in deploying [Santa](https://github.com/northpolesec/santa) to implement Binary Authorization
on MacOS environments. In particular, it is designed around supporting:

* Santa in `LOCKDOWN` Mode
* Realtime unblocking
* Machine-specific configurations

Addtionally, Rudolph uses Amazon Web Services and is ideal for teams that are too small to stand up or maintain more
sophisticated environments.

* Easy deployment: Set up the entire stack in 20 minutes. Tear it down in 1 minute
* (Almost) Zero maintaintence
* Proven scalability & cost-efficiency
* Scales up and down automatically
* High performance; Rudolph is _designed_ to support 60-second sync intervals on Santa sensors, for real-time unblocking

More information can be found in our [primer on Lockdown](/docs/lockdown.md).

Rudolph requires Santa 2026.8 or newer and is tested with 2026.8 and 2026.9. Santa 2026.10 and 2026.11 work too: their sync protocol is unchanged since 2026.9 (Santa 2026.11's new CEL field `env_values` needs Macs on 2026.11). Santa 2025.12 is supported for macOS 13 Macs only, with limits (see [configuring Santa](docs/configuring-santa.md)).


# Deployment

## Step 1) Deploy Rudolph
Start by deploying rudolph ([docs/deploy.md](docs/deploy.md)).


## Step 2) Deploying Santa Agents
Next, deploy and configure your Santa sensors ([docs/configuring-santa.md](docs/configuring-santa.md)).


## Step 3) Deploy Rules
Use the cli to sync rules ([docs/rules.md](docs/rules.md)). Every command and flag is in the [CLI reference](docs/cli.md); commands that write accept `--dry-run` to show what they would change.


## Further reading
* [Architecture](docs/architecture.md)
* [The sync process](docs/sync.md)
* [Device groups](docs/groups.md)
* [Events table](docs/events-table.md) (executions and file access events), which the read-only web view, rudolph-web, lists events and top binaries from
* [Fleet health and Lockdown readiness](docs/fleet-health.md): the daily lists of Macs that need attention, holiday mode, and which Macs are ready for Lockdown
* [Costs](docs/costs.md) and [security risks](docs/security-risks.md)
* [IAM for operators and deployers](docs/cli-iam.md): example policies for the CLI (read-only and rule administrator) and the deployer's `iam:PassRole`

