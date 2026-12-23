# gitdr, threat model

A STRIDE threat model. Data-flow diagram with trust boundaries, per-element threat
enumeration, a risk register, and residual risks. Tracks the design in
[`SPEC.md`](./SPEC.md), read it alongside [`SECURITY.md`](./SECURITY.md).

## 1. Scope, method, and the one goal

Method: STRIDE (Spoofing, Tampering, Repudiation, Information disclosure, Denial of
service, Elevation of privilege), applied per element of the DFD in §3. Each element that
crosses a trust boundary is examined for the applicable STRIDE categories with its
mitigation and residual risk. §7 rates the resulting threats by Likelihood times Impact.

The overriding goal: a full compromise of the source VCS or the runner must not let an
attacker destroy backups already written. Destination immutability is the backstop, and
everything else reduces the blast radius around it.

## 2. Assets

| Asset | Why it matters |
|---|---|
| Backups at rest (bundles, LFS, metadata) | The thing being protected. Must survive attacks on the VCS and on the pipeline |
| Run-manifest + ed25519 signature | Proves what was backed up and that artifacts are intact |
| Manifest signing key (private) | Forges manifests if stolen |
| Encryption KEK (`GITDR_ENCRYPTION_KEY`) | Decrypts backups if stolen |
| Source VCS credential | Read access to all source repos |
| Destination credential | Write access to backup storage |

## 3. Data-flow diagram

Rounded boxes are processes, cylinders are data stores, dashed frames are trust
boundaries.

```mermaid
flowchart TB
    OP(["Operator"])

    subgraph TB1["TB1 · runner: CI / K8s / VM"]
        direction TB
        SEC[("secrets + keys")]
        CFG[("config")]
        GITDR("gitdr process")
        GIT("git / git-lfs")
        WORK[("working dir")]
        LOGS["logs → stderr"]
        PROM[(".prom metrics")]
    end

    subgraph TB3["TB3 · object-store network"]
        STORE[("Object store<br/>S3 / GCS / Azure<br/>backups + signed manifest<br/>Object Lock / locked retention")]
    end

    subgraph TB2["TB2 · VCS network"]
        VCS("Source VCS: GitHub / GitLab")
    end

    OP -->|"config + secrets"| CFG
    OP --> SEC
    CFG --> GITDR
    SEC --> GITDR
    GITDR -->|"exec · TB4"| GIT
    GIT -->|"clone / fetch"| VCS
    GIT -->|"bundles"| WORK
    WORK --> GITDR
    GITDR --> LOGS
    GITDR --> PROM
    GITDR -->|"VerifyWorm · PutImmutable · Get · List"| STORE

    classDef worm stroke:#e3a649,stroke-width:2px;
    class STORE worm;
    style TB1 stroke-dasharray: 6 4
    style TB2 stroke-dasharray: 6 4
    style TB3 stroke-dasharray: 6 4
```

Trust boundaries. TB1 the runner (secrets live here, anything inside is as trusted as the
runner). TB2 the network to the VCS. TB3 the network to the object store (immutability is
enforced on the far side). TB4 the `gitdr` to `git` subprocess: argv and environment exposure,
and git and git-lfs parsing content an attacker controls while running as gitdr's own user.

## 4. Assumptions and out of scope

- The cloud provider correctly enforces Object Lock / locked retention once gitdr has
  verified it. Account root can't bypass COMPLIANCE within the window.
- The runner isn't already rooted before the job starts, the container runtime and kernel
  are sound, and TLS/PKI to the VCS and store is intact.
- Out of scope: availability of the upstream VCS, the cloud provider's own control plane,
  host or physical compromise of the runner before execution, and metadata fidelity (the
  issue/PR JSON is audit-only by design, not a confidentiality or integrity target).

## 5. STRIDE analysis (per element)

Ratings: L/M/H Likelihood times Impact. "Residual" is what remains after the mitigation.

### E1, flow: gitdr to Source VCS (TB2)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| S | Impersonated VCS endpoint | TLS cert validation, pinned base URL | L×M / low |
| T | MITM alters fetched repo data | TLS, and corruption is caught later by checksums on the stored artifact | L×M / low |
| I | Token leaked on the wire or in process args | Token injected via `GIT_CONFIG_*` env, never argv. TLS, redaction. The token goes only to the API base URL's scheme and host, and a redirect off it is refused before anything is sent there or read from it, so no other host can answer as the API and name the clone URLs | M×H / low |
| D | Somebody who can push commits a git-lfs pointer to an object that does not exist, and every backup of the repository fails from then on | The source's own word that it lacks an object, given twice, is not a failure: the copy is made, the signed manifest names the object and the run warns (`SPEC.md` §3). A pointer that gives a real object another size, or claims more bytes than git-lfs can count or than `backup.maxRepoSize` allows, still fails that repository, by name | M×M / low |
| D | Somebody who can push makes a repository so large that it fills the scratch disk, and the ones being copied beside it fail too | `backup.maxRepoSize`: a repository over it fails alone and by name, its clone stopped by the kernel and its LFS fetch by gitdr (`SPEC.md` §6). Off unless it is set | M×M / low with it set, med without |
| D | VCS rate-limits or blocks the run | Bounded concurrency, backoff and rate-limit waits, fail-closed | M×L / low |

### E2, subprocess: gitdr to git / git-lfs (TB4)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| T/E | Argument injection via crafted repo name or URL | `--` end-of-options guards, no shell, validated inputs | L×H / low |
| I | Token visible in argv or `/proc` | Auth via env, never the command line | M×H / low |
| I/E | A flaw in git or git-lfs, reached through crafted repository content, reads the run's secrets: from git's own environment, from gitdr's (`/proc/<pid>/environ`, `/proc/<pid>/mem`, ptrace), or from a file gitdr's user can read | git gets an allowlisted environment with none of gitdr's secrets in it. gitdr is non-dumpable from exec (its binary is root's, mode 0711) and again from its init (prctl). gitdr's own secrets leave its environment once read. Keys go in the environment rather than in files, and the VM secrets file is root's | M×H / med: files gitdr's user can read, the identity and metadata endpoints of the machine or pod, and the source credential, which git holds by design |
| T/E | A compromised git rewrites its configuration (`~/.gitconfig`) so that it runs again in later runs | Each run gets an empty `HOME` of its own (systemd `RuntimeDirectory`, the cron wrapper's `mktemp`, the chart's emptyDir), and git's configuration lives in a root-owned `/etc/gitconfig` | L×H / low |

### E3, data store: secrets and keys on the runner (TB1)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| I | Secrets in image, logs, or core dumps | No secrets baked in, env or mounted only, `redact.Secret`, no telemetry | M×H / med |
| T | Signing key swapped to forge manifests | Operator-controlled provisioning, keep the key off-runner or in KMS | L×H / med |
| E | A credential is over-scoped and reused | Source read-only, destination create/put-only, prefer keyless workload identity | M×H / low |
| E | A run holds the GitHub App private key, which mints a token for every installation of the App, so one compromised run reaches every organisation that installed it | `source.github.tokenPath`: the caller mints a read-only token for the one installation and the run reads it from a file, so the key never enters the run | M×H / low with a token file |

### E4, flow: gitdr to object store, VerifyWorm/PutImmutable (TB3)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| S | Impersonated store endpoint | SDK TLS, provider default credential chain | L×M / low |
| T | Writes land on a non-immutable destination | gitdr verifies immutability and warns loudly, `--require-worm` fails closed for a hard guarantee. WORM is the operator's responsibility | M×H / med |
| R | Ambiguity over what was written | Signed run-manifest records every artifact, key, size, checksum | n/a / low |
| I | What answers at an S3 endpoint sends gitdr to another address, an internal one or one in plain http | With an endpoint set no redirect is followed (`SPEC.md` §4) | L×M / low |
| D | What answers at an S3 endpoint goes silent, or never ends a listing or an error, and holds the run or floods its memory, log and manifest | An answer that does not begin or stops half way fails its call, a listing and an error are read up to a bound, and what a storage says is cut to 1,000 bytes (`SPEC.md` §4). An answer that is slow and keeps moving is not cut, so a run against a storage you do not trust needs `--deadline` | M×M / low with a deadline, med without |
| I | Data readable by the storage provider | Bucket SSE plus optional client-side envelope encryption | M×M / med |
| E | Credential able to delete or overwrite | No delete or overwrite method exists in the code, create-only `IfNoneMatch`, least-privilege cred | L×H / low |

### E5, data store: backups + signed manifest at rest (TB3)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| T | Object bytes flipped or swapped | SHA-256 per artifact plus ed25519-signed manifest (`verify` detects it). An object lock holds what gitdr stored within retention | L×H / low |
| T/D | Somebody who can write to the bucket puts another version, or a delete marker, on top of a backup | The lock keeps gitdr's version underneath. With the public key `restore` and `drill` find it by the signed manifest, and `verify` fails and names it (`SPEC.md` §7). On Google and Azure a retention policy refuses the write, unless the bucket or the container keeps versions, and there it has to be put back by hand | M×M / low |
| R | A forged "good" backup is planted | Manifest signature verified with the operator's public key | L×H / low |
| I | Bucket read access exposes contents | SSE plus optional client-side encryption (checksums cover ciphertext, so `verify` stays key-free) | M×M / med |
| D | Retention expires and objects become deletable | Set retention at or above your RPO and threat horizon (operator policy) | M×M / med |
| E | Privileged insider or root deletes early | COMPLIANCE blocks all principals within the window, GOVERNANCE does not | L×H / low (COMPLIANCE) |

### E6, process: gitdr pipeline itself (TB1 + supply chain)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| T | Trojaned binary, dependency, or image | Pinned deps plus `go.sum` plus `-mod=readonly`, `govulncheck`, SBOM, cosign keyless plus SLSA provenance, digest-pinned non-root shell-less image | L×H / low |
| R | A run leaves no auditable record | Signed manifest, structured logs, `gitdr_last_successful_run` metric | n/a / low |
| D | Partial or failed run reported as success | Fail-closed, non-zero exit on any repo or artifact failure, per-repo status in the manifest | L×H / low |

### E7, flow: operator to config and secrets (TB1)
| STRIDE | Threat | Mitigation | L×I / residual |
|---|---|---|---|
| T | Unsafe config (gate disabled, GOVERNANCE, weak retention) | Safe defaults (COMPLIANCE expected, gate on), `doctor` surfaces the actual lock state before the run | M×M / med |
| T | A misspelt setting asks for a guarantee nobody gives | A key gitdr does not know and a value it cannot read stop the run before anything is written, and name what was meant (`SPEC.md` §6). A misspelt `GITDR_` variable is only a warning, since the prefix is not gitdr's alone | M×M / low |
| S/E | Who may submit config or trigger a run | Runner RBAC, operator responsibility (§8) | n/a / med |

## 6. Mapped attack scenarios

The headline scenarios, resolved by the controls above.

- Org wiped or account compromised (E1, E5). Prior backups are in separate, immutable
  storage. Restore from the last good run.
- Ransomware or compromised CI holds the pipeline plus the destination credential (E3, E4,
  E5). Create-only credential plus COMPLIANCE retention. What gitdr stored can't be deleted. Another
  tool with the same credential can put a version on top of it, and a restore with the public key
  reads the one underneath.
- Tamper with backups at rest (E5). Checksums plus signed manifest detect it, and
  immutability prevents it within the window.
- Supply-chain attack on gitdr (E6). Verify cosign signatures and provenance before you
  deploy. Pinned, scanned, minimal dependencies.

## 7. Risk register (top threats)

| ID | Threat | L | I | Risk | Primary control |
|---|---|---|---|---|---|
| T1 | Compromised pipeline or credential purges backups | M | H | High | Create-only API plus COMPLIANCE Object Lock (when configured) |
| T2 | Backups written without real immutability | M | H | High | WORM verified and warned, `--require-worm` to enforce, `doctor` surfaces it |
| T3 | Secret exfiltration from the runner | M | H | High | Env-only plus redaction plus least privilege plus keyless WI |
| T4 | Supply-chain compromise of gitdr | L | H | Med | cosign/SLSA/SBOM, pinned deps, hardened image |
| T5 | Backup tampering at rest | L | H | Med | Checksums plus signed manifest plus Object Lock |
| T6 | Confidentiality vs the storage provider | M | M | Med | Client-side envelope encryption |
| T7 | Retention expiry leaves data deletable | M | M | Med | Retention at or above RPO, lifecycle policy |
| T8 | Signing-key or KEK compromise | L | H | Med | Keys off-runner (KMS/HSM), scoped, rotated, stored apart from backups |
| T9 | A git or git-lfs flaw, reached through repository content, reads the run's secrets | M | H | Med | Allowlisted git environment, gitdr non-dumpable (0711 binary plus prctl), keys in env not files (a short-lived token for one destination may be a file, §8), an empty `HOME` per run |

## 8. Residual risks and operator responsibilities

The High risks drop to Low only if the operator holds up their side.

- Lock retention in COMPLIANCE (GOVERNANCE and unlocked policies are bypassable).
- Scope the destination credential create/put-only and the source read-only, and prefer
  keyless workload identity.
- Keep the signing key and KEK off the runner where possible, and separate from the
  backups they protect. Rotate them.
- WORM is not enforced by default. A non-immutable destination voids the immutability
  guarantee. Set `worm.require` (`--require-worm`) in production, and verify the bucket's
  object-lock yourself.
- Choose a retention window that matches your RPO, and enable client-side encryption when
  the storage provider must not read your data.
- Verify release signatures before you deploy.
- Give gitdr its keys in the environment, not as files: git runs as gitdr's user and can read
  any file that user can. Install the binary owned by root with mode 0711, as the image does, and
  keep the secrets file on a VM root's (`deploy/README.md`). The exception is an identity token that
  a cloud's SDK reads from a file (`SPEC.md` §5), as `source.github.tokenPath` is for GitHub's. A git
  that reads the file can exchange the token too, and holds that identity until the credential it
  gets expires. So let the token last an hour at most and open one destination, to create-only
  writes. Such a git can then add objects there and read what the identity may read, and it can
  delete nothing. *Added 2026-12-22.*
- Give each run an empty `HOME` of its own, and keep git's configuration in a root-owned
  `/etc/gitconfig`.

Accepted, un-mitigated by design: upstream VCS availability, metadata fidelity (audit-only
issue/PR JSON), confidentiality without client-side encryption, and the fact that a runner
compromised during a run can read that run's secrets and in-flight data. It still can't
delete prior immutable backups. Likewise a git compromised through repository content can use
the source credential it is given and reach what gitdr's user can: files, and the identity and
metadata endpoints of the machine or pod.
