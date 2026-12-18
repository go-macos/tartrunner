# tartrunner

Ephemeral [Tart](https://tart.run) macOS VMs as just-in-time GitHub Actions
runners, so macOS CI jobs do not depend on a starved `macos-latest` pool
(go-fleettools/fleettools#363).

Each runner lives for exactly one job:

```
tart clone <baked image> ghr-job-<id>   ->  tart run --no-graphics
  -> POST /orgs/<org>/actions/runners/generate-jitconfig   (label go-macos-tart)
  -> JIT config piped to the guest on stdin (tart exec -i), run.sh --jitconfig
  -> one job -> VM stopped and deleted, runner removed -> a fresh one replaces it
```

* At most 2 slots (Apple's licence: two macOS VMs at once per host); default 1.
* Only VMs named `ghr-job-*` (and images `ghr-image-*`) are ever touched. At
  start-up, orphan `ghr-job-*` VMs and runners left by a crash are removed.
* The token is read from a mode-600 file (`~/.github-token`), never from the
  environment, an argument or a URL. On the host the JIT config never appears
  in an argument or on a shared directory: it goes in over `tart exec -i` stdin
  (inside the guest, `run.sh` receives it in its own argv, which only the
  single-job VM can see).
* `run` and `clean` take an exclusive lock (`tartrunner/host.lock` in the user
  cache directory): a second `run`, or a `clean` while a pool is running, is
  refused instead of deleting a live job's VM.
* `--job-timeout` bounds a job from the moment it starts; an idle runner is
  recycled after `--idle-max` (default 1 h) without a job, which is not an error.
* `bake` disables password SSH in the image (the base ships `admin`/`admin`);
  the account password itself stays, autologin and the guest agent need it.
* Runs as a user LaunchAgent, no sudo rule. Every job VM is started with `tart run --net-softnet` and tartrunner refuses to start one without it: Softnet filters the guest's packets so it cannot reach the LAN, private ranges or a sibling VM. Softnet needs root. Tart runs the first `softnet` on its PATH directly and accepts a root-owned, set-user-ID one, so tartrunner uses its own root-owned copy and puts its directory first on the PATH of the `tart run` child. No sudoers rule exists: a rule (or a SUID bit) on the Homebrew binary, which the user owns in a user-writable tree, would be root for every process of that user, a CI job that escaped its VM included. Install the copy once (two commands, then check):

```
sudo install -d -m 0755 -o root -g wheel /usr/local/libexec/tartrunner
sudo install -m 4750 -o root -g admin /opt/homebrew/bin/softnet /usr/local/libexec/tartrunner/softnet
tartrunner doctor
```

`tartrunner doctor` (and every `tart run`, internally) refuses unless the copy is a regular file owned by root with the set-user-ID bit, not group/world-writable, and every parent directory from `/` is a real directory owned by root and not group/world-writable. After `brew upgrade softnet` the copy stays stale: `doctor` reports the version mismatch, and the two `install` commands refresh it.

Measured on the deployment host (Tart with Softnet 0.26.0): with `--net-softnet` alone the guest reaches github.com but not the Mac's LAN address, the LAN router or a sibling VM, and it DOES reach its vmnet gateway, which is the Mac itself (ssh on 22 and SMB on 445 answered, and the gateway is the guest's DNS server). So every job VM is also started with `--net-softnet-block=10.0.0.0/8,172.16.0.0/12,192.168.0.0/16,169.254.0.0/16,100.64.0.0/10,224.0.0.0/4`, and tartrunner refuses to start one without it (multicast is in the block: without it the gateway still answered `ping 224.0.0.251` and the guest could browse the Mac's Bonjour services). With the block, the gateway no longer answers ping, 22 or 445 and public addresses stay reachable; because DNS went through the gateway, tartrunner points the guest at public resolvers (`1.1.1.1`, `9.9.9.9`, via the guest's passwordless `sudo networksetup`) before registering the runner, and abandons the VM if that fails.

Residual risk of the SUID copy: any process running as a member of the `admin` group on the Mac, a CI job that escaped its VM included, can execute it and so run softnet as root with arguments of its choosing (Tart's own design: it requires a root-owned set-user-ID softnet). No file write or code execution was found in softnet's argument handling, but a root process that parses attacker-chosen input is there. Still treat every allowed repository as trusted code.

VPN egress: the job VM reaches the internet through the Mac's own connection, so when the Mac is on a VPN the guest's public traffic follows whatever routes the Mac has for it. The `--net-softnet-block` list drops every private range (including `10.0.0.0/8`, `172.16.0.0/12`, `192.168.0.0/16`, `100.64.0.0/10`) before the packet reaches the Mac, so a corporate network reachable only through the VPN on those ranges is not exposed to a job. A VPN that routes public addresses (a split-tunnel exception, an internal service on a public IP) is not covered by the block list, and this has not been measured with a VPN up: keep the Mac off such a VPN while the agent runs, or add the ranges to the block list.

Runner PATH: the runner hands every job the PATH written to the runner's `.path` at bake time, `/usr/local/go/bin:/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin` (the `runnerPath` constant in `bake.go`; a test fails if this README and the constant differ). Go is first, so it is the baked one; `GOTOOLCHAIN=local` and `GOFLAGS=-buildvcs=false` come from the runner's `.env`. The job's PATH is the guest's, never the host's: the softnet directory that tartrunner prepends applies only to the host-side `tart run` process.

## Commands

```
tartrunner bake            # build the image: cirruslabs tahoe base + Go pinned by SHA-256 from go.dev
tartrunner group --repos appbundle,notchd \
    --workflow go-macos/tartrunner/.github/workflows/darwin.yml@refs/tags/v0.2.0
tartrunner install-agent   # LaunchAgent that runs `tartrunner run`
tartrunner run             # the pool, in the foreground
tartrunner clean           # remove orphan ghr-job-* VMs and runners
```

`bake` is the committed recipe: the base image ships the actions/runner and the
Tart guest agent; the recipe adds `/usr/local/go` (archive verified against the
checksum go.dev publishes), a runner `.path` and `GOTOOLCHAIN=local`.

## Security model (fleettools#493, option c)

The go-macos repositories are public, so a self-hosted runner is reachable by
pull requests. The defences, all applied by `tartrunner group`:

1. Self-hosted jobs live in ONE reusable workflow,
   [`darwin.yml`](.github/workflows/darwin.yml), in this repository, called at a
   pinned tag. It takes no secret and no `pull_request_target`.
2. The runner group `macos-tart` is `restricted_to_workflows` with that file at
   that tag selected, and visibility `selected` (only the named repositories).
3. The organisation fork-PR approval policy is `all_external_contributors`.
4. Every job runs in a throw-away VM, destroyed afterwards.

Audit with `runnerguard go-macos` (clean = exit 0).

## Using it

```yaml
jobs:
  darwin:
    uses: go-macos/tartrunner/.github/workflows/darwin.yml@v0.2.0
    with:
      go-version: '1.27.5'   # the baked Go must be at least this
      vet-tags: live         # optional: an extra `go vet -tags live ./...`
      build: true            # optional: also `go build ./...`
```

Up to v0.1.x the baked Go had to equal `go-version`; from v0.2.0 it must be the same or newer (a scratch module at that version has to load under `GOTOOLCHAIN=local`). The image is rebaked with `tartrunner bake --go <version>`.

## Licence

BSD-3-Clause.
