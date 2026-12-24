# Quickstart

From nothing to a verified, immutable backup of one repo.

gitdr is a single static Linux binary that runs as a one-shot job. On macOS, run the
container (`ghcr.io/gitdr-io/gitdr`).

## 1. Get the binary

```sh
# container
docker run --rm ghcr.io/gitdr-io/gitdr version
# or build from source (Go 1.26+)
make build && ./bin/gitdr version
```

The container has the tools gitdr runs. The binary uses the machine's own `git`, and `git-lfs`
3.2.0 or later when your repositories use LFS.

## 2. Make a WORM bucket

gitdr strongly recommends an immutable destination. It warns if the bucket isn't WORM,
and `--require-worm` makes it fail closed. Immutability is the whole point of a
ransomware-resistant backup, so set one up. Pick your provider.

**AWS S3**, Object Lock on a new bucket:
```sh
aws s3api create-bucket --bucket my-worm-bucket --region us-east-1 \
  --object-lock-enabled-for-bucket
aws s3api put-object-lock-configuration --bucket my-worm-bucket \
  --object-lock-configuration \
  '{"ObjectLockEnabled":"Enabled","Rule":{"DefaultRetention":{"Mode":"COMPLIANCE","Days":30}}}'
```

A bucket you already have can be given a lock too. On AWS turn versioning on first, then run the
second command above:
```sh
aws s3api put-bucket-versioning --bucket my-worm-bucket \
  --versioning-configuration Status=Enabled
```
On Backblaze B2 it is a setting of the bucket
([Backblaze docs](https://www.backblaze.com/docs/cloud-storage-object-lock)). On either the lock
cannot be turned off again. Only copies made after that are locked, and a repository that has not
changed is not copied again for up to 30 days. To have a locked copy of one sooner, name it in the
next day's run: `gitdr backup --recopy acme/api`.

**Google Cloud Storage**, locked retention policy (the lock is irreversible):
```sh
gcloud storage buckets create gs://my-worm-bucket --location=US \
  --uniform-bucket-level-access --public-access-prevention --retention-period=30d
gcloud storage buckets update gs://my-worm-bucket --lock-retention-period
```

**Azure Blob**, a container with a time-based retention policy, then lock the policy
([Azure docs](https://learn.microsoft.com/azure/storage/blobs/immutable-policy-configure-container-scope)).
Version-level immutability on its own locks nothing, and an unlocked policy can be shortened or
deleted. Only Azure Resource Manager says whether a policy is locked, so set
`destination.azure.subscriptionID` and `resourceGroup` and run gitdr as an Entra ID identity
(managed identity, workload identity or service principal). Without them gitdr reports the
container as `unknown`.

### Scope the credential

gitdr never deletes, so its credential should not be able to. The lists below come from the
storage calls the engine makes (`internal/dest/s3/s3.go`) for `backup`, `verify` and `drill`.

**AWS S3**, for the job that runs `backup` (and `drill`, which stores a report). This policy was
tested on a live account on 2026-12-23, with v0.1.28 and a session that had it and nothing else.
`doctor`, `backup`, `verify`, `drill` and an upload in parts with a lock all passed. AWS refused
everything else that was tried: deleting a copy or one version of it, bypassing a governance lock,
shortening a lock, changing the bucket's lock, versioning, lifecycle or policy, deleting the bucket,
listing the account's buckets and touching another bucket.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "BucketLockAndListing",
      "Effect": "Allow",
      "Action": ["s3:GetBucketObjectLockConfiguration", "s3:ListBucket", "s3:ListBucketVersions"],
      "Resource": "arn:aws:s3:::my-worm-bucket"
    },
    {
      "Sid": "ReadObjects",
      "Effect": "Allow",
      "Action": ["s3:GetObject", "s3:GetObjectVersion", "s3:GetObjectRetention"],
      "Resource": "arn:aws:s3:::my-worm-bucket/*"
    },
    {
      "Sid": "CreateObjects",
      "Effect": "Allow",
      "Action": ["s3:PutObject", "s3:PutObjectRetention"],
      "Resource": "arn:aws:s3:::my-worm-bucket/*"
    }
  ]
}
```

| Action | S3 call | Why |
|---|---|---|
| `s3:GetBucketObjectLockConfiguration` | `GetObjectLockConfiguration` | the WORM check before every backup, and `doctor`. Without it the verdict is `unknown` and backups are written without retention. A bucket that says it has no Object Lock configuration is believed once a listing of one key, under `s3:ListBucket`, shows it exists |
| `s3:ListBucket` | `ListObjectsV2` | the previous manifest, the resume check, whether the copy of an unchanged repository is still there, the manifest a drill or restore looks up, the LFS archive |
| `s3:ListBucketVersions` | `ListObjectVersions` | looking under an object that is not the one gitdr stored. With it `verify` can say that a copy was written over |
| `s3:GetObject` | `GetObject`, `HeadObject` | reading manifests, signatures and artifacts back. `HeadObject` is the create-only check before each write when `endpoint` is set, and how a write whose answer was lost is settled |
| `s3:GetObjectVersion` | `GetObject` with a version | reading gitdr's own copy from under what was put on top of it, for `drill` |
| `s3:GetObjectRetention` | `GetObjectRetention` | confirming that a run's objects hold their lock, on the smallest it wrote and the largest, so a single PUT and an upload in parts are both checked. Optional: without it the manifest says `not-checked` |
| `s3:PutObject` | `PutObject`; `CreateMultipartUpload`, `UploadPart`, `CompleteMultipartUpload` | artifacts, the signed manifest, the drill report. An artifact over 4 GiB goes in parts, and AWS authorizes those three calls under `s3:PutObject` |
| `s3:PutObjectRetention` | `PutObject` or `CreateMultipartUpload` with `x-amz-object-lock-*` headers | AWS requires it to set retention on a new object, and `backup` does on every write to a bucket it confirmed immutable |

`s3:PutObjectRetention` also allows the `PutObjectRetention` call on existing objects. Under
COMPLIANCE that can only lengthen a lock, and under GOVERNANCE shortening one also needs
`s3:BypassGovernanceRetention`, which this policy leaves out. gitdr never makes that call.

`s3:GetObjectRetention` also decides what a write settled after a lost answer records.
`HeadObject` shows an object's lock only to a key allowed it, and gitdr records the lock it is
shown, so without it that artifact's `retainUntil` in the manifest is `0001-01-01T00:00:00Z`
rather than a date the store never showed.

Left out on purpose: `s3:DeleteObject`, `s3:DeleteObjectVersion`, `s3:AbortMultipartUpload`,
`s3:BypassGovernanceRetention`, `s3:PutObjectLegalHold`, `s3:PutBucketObjectLockConfiguration`,
`s3:PutLifecycleConfiguration`, `s3:PutBucketPolicy`.

Two things a policy cannot stop. `s3:PutObject` can always add a new version under an existing
key; Object Lock keeps the old one, `verify` catches the swap by its checksum, and `restore` reads the
old one when it has the public key. And if the
bucket encrypts with SSE-KMS under your own key, add `kms:GenerateDataKey` for writing and
`kms:Decrypt` for reading, on that key.

An auditor re-running the proof (`verify`, `restore`, `drill -no-report`) needs only
`s3:ListBucket` on the bucket and `s3:GetObject` on its objects. `verify` alone needs only
`s3:GetObject`. Give whoever restores `s3:ListBucketVersions` on the bucket and
`s3:GetObjectVersion` on its objects as well. They are for a copy that somebody wrote over, which is
the day you need the restore.

**Backblaze B2**, an application key restricted to the bucket. This list is derived from the code and
has not been tested on a live account the same way. Run `gitdr doctor`, then one `backup`, `verify`
and `drill`, before you rely on it.

```sh
b2 key create --bucket my-worm-bucket gitdr-backup \
  listFiles,readFiles,writeFiles,readBucketRetentions,writeFileRetentions,readFileRetentions
```

| Capability | S3 call | Why |
|---|---|---|
| `readBucketRetentions` | `GetObjectLockConfiguration` | the WORM check |
| `listFiles` | `ListObjectsV2` | as `s3:ListBucket` above, the WORM check included |
| `readFiles` | `GetObject`, `HeadObject` | reading back. B2 answers `If-None-Match` with 501, so gitdr checks every key with `HeadObject` before it writes |
| `writeFiles` | `PutObject`; `CreateMultipartUpload`, `UploadPart`, `CompleteMultipartUpload` | artifacts, manifests, drill reports. An artifact over 4 GiB goes in parts |
| `writeFileRetentions` | `PutObject` or `CreateMultipartUpload` with Object Lock headers | Backblaze documents it as required to set a retention on upload (for its native upload call; its S3 page does not say either way) |
| `readFileRetentions` | `GetObjectRetention` | the post-write lock check. Optional, as on AWS |

Left out on purpose: `deleteFiles`, `bypassGovernance`, `writeBucketRetentions`, `writeBuckets`,
`deleteBuckets`, `writeFileLegalHolds`, `shareFiles`, and every `*Keys` capability.
Backblaze says a key restricted to one bucket needs `listAllBucketNames` for "compatibility with
SDKs and integrations". gitdr never lists buckets, so try without it and add it only if the key
is refused.

One B2 difference: `writeFiles` also lets a key hide a file through B2's native API. Hiding is
not deleting, the earlier versions stay and a locked one cannot be removed. `verify` reports a hidden
bundle, and `restore` with the public key reads the version underneath.

The auditor's key needs `listFiles,readFiles`.

**Incomplete uploads.** An artifact over 4 GiB goes up in parts. A run stopped in the middle of
one leaves those parts behind as an upload that never completes. It is not an object, `ls` does
not show it, and AWS bills it as storage. gitdr never aborts an upload, because the key it runs
with can take nothing away, so give the bucket a lifecycle rule that ends an incomplete upload
after three days, longer than any one upload takes. On AWS:

```json
{"Rules": [{"ID": "end-incomplete-uploads", "Status": "Enabled", "Filter": {},
  "AbortIncompleteMultipartUpload": {"DaysAfterInitiation": 3}}]}
```

```sh
aws s3api put-bucket-lifecycle-configuration --bucket my-worm-bucket \
  --lifecycle-configuration file://lifecycle.json
```

The rule ends uploads and touches no object, locked or not. On B2 the same rule is a lifecycle
rule with `"daysFromStartingToCancelingUnfinishedLargeFiles": 3` and nothing else set: a
`daysFromHidingToDeleting` in it would delete hidden files. MinIO ends incomplete uploads on its
own after a day (`stale_uploads_expiry`).

## 3. Source credentials (read-only)

- GitHub. Create a GitHub App with read-only repo and metadata, install it, note the App
  ID and Installation ID, and download the private key (PEM).
- GitLab. A project or group access token with `read_api` and `read_repository`.

## 4. Manifest signing key

Every run writes an ed25519-signed manifest. Make the keypair once.

```sh
openssl genpkey -algorithm ed25519 -out manifest-signing.pem
openssl pkey -in manifest-signing.pem -pubout -out manifest-public.pem
```

The `openssl` that comes with macOS cannot make this kind of key. Install the current one first:

```sh
brew install openssl
export PATH="$(brew --prefix openssl)/bin:$PATH"
```

Keep `manifest-signing.pem` secret and off the runner if you can. `verify` only needs the
public key.

## 5. Config

Copy `config.example.yaml` to `config.yaml` and set the source and destination. A minimal
GitHub to S3 setup:

```yaml
source:
  type: github
  repo: "acme/api"
  github: { appID: 123456, installationID: 7890123 }
destination:
  type: s3
  s3: { bucket: my-worm-bucket, region: us-east-1 }
  retention: { mode: COMPLIANCE, days: 30 }
manifest:
  publicKeyPath: ./manifest-public.pem
worm: { require: false } # warn on non-WORM and proceed. true means fail closed
```

Any field can also be set by a variable named after its path, such as `GITDR_WORM_REQUIRE=true`.
gitdr stops on a key it does not know and on a value it cannot read, and says where it is.

Repositories are copied through `TMPDIR`. With `backup: { maxRepoSize: 20GiB }` one that outgrows
the disk fails by itself, by name, and the others are still copied. Leave room for twice that, for
each of the `backup.concurrency` repositories (4) copied at once.

## 6. Secrets (env only, never in the YAML)

```sh
export GITDR_GITHUB_APP_PRIVATE_KEY="$(cat github-app.pem)"
export GITDR_MANIFEST_SIGNING_KEY="$(cat manifest-signing.pem)"
export AWS_ACCESS_KEY_ID=... AWS_SECRET_ACCESS_KEY=...   # or use an instance role
```

## 7. Preflight, then back up

```sh
gitdr doctor --config config.yaml     # checks config, source auth, and the WORM lock
gitdr backup --config config.yaml     # clone, bundle, sha256, immutable upload, signed manifest
```

`doctor` writes nothing. `backup` exits non-zero on any failure, so treat that as a failed
backup. The run prints the manifest key.

To check only the bucket, before any source is set up, run

```sh
gitdr doctor --config config.yaml --only destination
```

It reads the destination block and nothing else, so the config needs no source and the machine
needs no git. Add `--output json` for a document a script can read. Its `verdict` says what the
bucket locks, see [`../SPEC.md`](../SPEC.md) §11. doctor gives up after 45 seconds, or the
`--timeout` you give it, and says which check ran out of time.

## 8. Verify

```sh
gitdr verify --config config.yaml --manifest <manifest-key-from-step-7>
```

`signature valid: true, artifacts N/N ok` means the run is signed and intact.

## 9. Prove it restores

`verify` re-reads the artifacts and rechecks their checksums, which says the copy is intact.
It does not say the copy comes back. `drill` restores it and compares what came back:

```sh
gitdr drill --config config.yaml --manifest <manifest-key-from-step-7> --output json
```

Every repository is compared against the bundle's own header and against the ref map the
manifest signed. Refs a clone creates nothing for, `refs/merge-requests/*` and the like, are
counted apart and named rather than folded into the total. Non-zero exit if anything fails to
restore or comes back at a different commit. The signed report is stored beside the manifest,
under the same retention as the artifacts on a locked bucket, and `reportKey` in the JSON says
where.

A run copies only the repositories that changed. The drill restores the others too, from the
earlier run that copied them, and `copyManifestKey` in the JSON names that run's manifest. So it
answers for every repository the run protects, and it takes the time and the download of restoring
all of them. `--sample 10` restores only the first ten in slug order, the same ten every time, and
the report says it was a sample.

An auditor can re-run the same proof from your bucket without your signing key. Give them read
access (see step 2) and the public key, and they run:

```sh
gitdr drill --config config.yaml --manifest <manifest-key-from-step-7> --no-report
```

It checks the manifest's signature and runs the same comparison, and writes and signs nothing,
which the output says.

For a restore you drive by hand, follow [`../RESTORE-RUNBOOK.md`](../RESTORE-RUNBOOK.md).

## 10. Schedule it

- Kubernetes. The Helm chart in [`../charts/gitdr`](../charts/gitdr) (CronJob).
- VM. The systemd timer or cron sample in [`../deploy`](../deploy).
- CI. Call `gitdr backup` from your pipeline.

## Optional: client-side encryption

To keep the storage provider from reading your data, set `encryption.enabled: true` and
give it a 32-byte key in `GITDR_ENCRYPTION_KEY` (64-char hex, base64, or raw). `verify`
stays key-free. `restore` needs the key.
