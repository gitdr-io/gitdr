# Restore Runbook

How to get your repos back from a gitdr backup, one repo or a whole org gone dark.
Practice this before you need it.

## Before you start

You need:

- The gitdr binary or container, same major version that wrote the backup.
- Read access to the destination bucket. A read-only credential is enough, restore never
  writes to the destination.
- A config file pointing at that destination (`--config`), same as for backup.
- For `verify`, and for `restore --manifest`, the manifest public key
  (`manifest.publicKeyPath` in config). Set it for every restore: it is also what finds a copy that
  somebody wrote over.
- If backups were encrypted, the encryption key in `GITDR_ENCRYPTION_KEY`. `verify`
  doesn't need it, checksums cover the stored ciphertext.

## Object layout (what's in the bucket)

```
{host}/{org}/{repo}/{YYYY-MM-DD}/{repo}.bundle         git data (full mirror)
{host}/{org}/{repo}/{YYYY-MM-DD}/{repo}.sha256         checksum of the bundle
{host}/{org}/{repo}/{YYYY-MM-DD}/{repo}.meta.json      metadata (audit/reference)
{host}/{org}/{repo}/{YYYY-MM-DD}/{repo}.lfs.tar        LFS objects (if any)
{host}/{namespace}/manifests/{timestamp}.manifest.json signed run-manifest (plus .sig)
```

So a backup of `github.com/acme/api` from 2026-06-01 lives under
`github.com/acme/api/2026-06-01/`. On GitLab `{org}` can be a group path, so the project `api`
in the subgroup `acme/platform` lives under `gitlab.com/acme/platform/api/2026-06-01/`.

A run files one manifest, under the deepest namespace that holds every repository it covered.
On GitHub that is the organisation. On GitLab it is the group above every subgroup the run
covered, or `{host}/manifests/` when the run covered namespaces that share nothing, a group and
a user's projects for instance. The manifest is named for the moment the run finished, in UTC:
`20260601T020000Z.manifest.json`.

## 1. Find the run

`backup` prints the key of the manifest it wrote: `manifestKey` in `--output json`, and the
`manifest:` line of its text output. If you kept it, you have the run. Otherwise list the
manifests and pick the run you want (use your cloud's CLI, like `aws s3 ls`,
`gcloud storage ls`, `az storage blob list`):

```sh
aws s3 ls s3://my-worm-bucket/github.com/acme/manifests/
```

## 2. Verify before you trust it

```sh
gitdr verify --config config.yaml \
  --manifest github.com/acme/manifests/20260601T020000Z.manifest.json
```

This checks the ed25519 signature and re-downloads every artifact to confirm its SHA-256.
Exit code is non-zero on any signature or checksum mismatch. A clean `signature valid:
true, artifacts N/N ok` means the run is intact.

## 3. Restore a repository

With a public key configured, name the run's manifest and the repository in it:

```sh
gitdr restore --config config.yaml \
  --manifest github.com/acme/manifests/20260601T020000Z.manifest.json \
  --repo acme/api \
  --out ./restore/api
```

The manifest has to verify before gitdr believes any of it, and every artifact is then checked
against it. The host and date come from the manifest, so `--host` and `--date` are refused next
to `--manifest`. `--repo` is the repository's slug as the manifest records it, and it splits at
the last slash: `--repo acme/platform/api` is the project `api` in the GitLab group
`acme/platform`. This is also the form for a repository a drill passed. Give it the repository's
`copyManifestKey` from the drill report, or the report's `manifestKey` when the repository has
none, and the restore is the one the drill ran.

Without `--manifest`, give the host and the date of the copy:

```sh
gitdr restore --config config.yaml \
  --host github.com \
  --repo acme/api \
  --date 2026-06-01 \
  --out ./restore/api
```

With a public key, gitdr then looks for the manifest of the run that wrote that copy, in the
repository's namespace, each namespace above it and then `{host}/manifests/`, among runs that
finished on that date or the next day. That covers every run from v0.1.20 on that finished within
a day of the copy. A manifest that gitdr v0.1.19 or older filed under another namespace, or a longer run's,
is reached only with `--manifest`.

Either way gitdr downloads the bundle, re-checks its checksum, runs `git bundle verify`, clones
it into `--out`, and then compares the refs of what it just cloned against the ref-to-commit map
the bundle itself declares. If encryption was used, set `GITDR_ENCRYPTION_KEY` first.

That last check is the one to keep. It prints a line like:

```
refs: 8 of 8 declared by the bundle present at the same commit
```

Because git is content-addressed, a matching commit id covers that commit's tree, its files
and its entire ancestry. So this line is not a spot check, it is the statement that the
restored history is the backed-up history. A ref that is missing or points somewhere else
fails the command with a non-zero exit and names the first one that differs, so a restore that
did not reproduce the repository cannot be mistaken for one that did.

If the counts differ, gitdr says which refs it could not account for. Refs outside
`refs/heads/*` and tags — `refs/notes/*`, `refs/merge-requests/*`, `refs/keep-around/*` — are
reported separately and are not a failure: `git clone` does not create them, so their objects
are restored with nothing pointing at them. To get them back, fetch them from the bundle by
name.

Keep the output. SOC 2 A1.3.2, CIS v8.1 11.5, ISO 27001 A.8.13, CSA CCM BCR-08 and NIS2
implementing regulation (EU) 2024/2690 Annex 4.2.3 and 4.2.6 all want a tested restore with a
documented result, and this is that result without a screenshot.

## 4. Sanity-check the restored repo

gitdr has already compared every ref against the bundle. This is the independent look.

```sh
cd ./restore/api
git log --oneline -5
git fsck --full
git for-each-ref            # all branches and tags present?
```

If the restore ended with `nothing is checked out`, the repository's `HEAD` named a branch that did
not exist when it was copied, so there was no default branch to check out. Every branch is under
`refs/remotes/origin/`. Check one out with `git switch <branch>` before `git log`, and its LFS files
are filled in from the objects the restore put back. *From v0.1.23. Before it, such a repository
had no complete copy.*

### Check the LFS files are files

If the repository uses Git LFS, confirm the working tree holds real content and not pointers:

```sh
git lfs ls-files -n | while read -r f; do
  head -c 41 "$f" | grep -q '^version https://git-lfs' && echo "STILL A POINTER: $f"
done
```

Silence means every tracked file was materialised. A pointer file is about 130 bytes of text
where your data should be.

`gitdr restore` does this itself from v0.1.5 and fails the restore if anything is still a
pointer. **Before v0.1.5 it did not.** A clone from a bundle carries no LFS filter
configuration, and `git lfs checkout` exits 0 without doing anything when that configuration
is missing — so a restore onto a fresh machine, which is the usual machine in a disaster,
could report success over pointer files. If you restored with an earlier version, re-run the
check above against that copy. In that case the objects were backed up correctly; they are in
the run's `.lfs.tar` and nothing was lost from the bucket.

**Until v0.1.20 the check ran only when the backup had an `.lfs.tar`.** A backup taken with
`backup.lfs: false`, or where git-lfs was not installed, stores no LFS objects at all, and its
restore passed with pointers in place of those files. From v0.1.20 every restore reads the tree
back, and that case fails with `came back as git-lfs pointers` and says the content was not
backed up. The restored tree stays in `--out`. The files' content is not in the bucket; get it
from the source, if it still exists, and turn LFS on for the next backup.

**A file the source had no content for stays a pointer.** An LFS object can be missing at the source,
lost there or never pushed, and the copy is then made without it. The signed manifest names it, so a
restore with `manifest.publicKeyPath` set succeeds and says how many files are pointers for that
reason. To see which objects they are:

```sh
jq -r '.repos[] | select(.slug == "acme/api") | .lfsMissing[]? | "\(.oid) \(.copiedAt // "no copy has it")"' manifest.json
```

A time after the id means the source had the object once, and it is the time of the newest copy that
has it. Restore that copy by its date, which is the day of that time, or the day before when its run
went past midnight UTC. Then give the object back to the source from the restored tree, and the next
backup has it again:

```sh
git lfs push --object-id https://github.com/acme/api.git <oid>
```

*After v0.1.27. Up to then such a repository failed.*

### If somebody wrote over the copy

A key that can write to a bucket with versions can put something on top of a backup, or a delete
marker. The object lock keeps what gitdr stored underneath. On S3 and S3-compatible storage nothing
changes in the commands above: with `manifest.publicKeyPath` set, the restore reads the version the
signed manifest records and ends with a note that says what was written over and when. `verify` fails
and names each version:

```
FAIL github.com/acme/api/2026-06-01/api.bundle: written over at 2026-06-20T03:04:05Z. What gitdr stored is still there, as version "..."
```

Find out whose key did it and revoke that key. When the manifest itself was deleted a listing no
longer shows it, so pass its key with `--manifest`. `aws s3api list-object-versions` shows the keys
that a delete marker hides.

If the restore says it was refused a version, the key it reads with needs `s3:ListBucketVersions` and
`s3:GetObjectVersion`, or `listFiles` and `readFiles` on Backblaze B2.

Google Cloud Storage and Azure refuse such a write under a retention policy, unless the bucket has
Object Versioning or the container has version-level immutability. gitdr does not look underneath
there. Put the older version back on top, and `gitdr verify` says whether it is the right one:

```sh
gcloud storage ls --all-versions gs://my-worm-bucket/github.com/acme/api/2026-06-01/
gcloud storage cp "gs://my-worm-bucket/github.com/acme/api/2026-06-01/api.bundle#1360887759327000" \
  gs://my-worm-bucket/github.com/acme/api/2026-06-01/api.bundle
```

On Azure, [copy the version over the blob](https://learn.microsoft.com/azure/storage/blobs/versions-manage-dotnet#copy-a-previous-blob-version-over-the-base-blob),
and the copy becomes the current one.

*After v0.1.27. Up to then a restore of such a copy failed.*

## 5. Re-home to a new VCS

Create the org or project on the new host, and an empty repository in it. gitdr restores git data,
not org settings. Then push every branch and tag from the restored folder:

```sh
git remote set-head origin --delete
git push https://new-host/acme/api.git 'refs/remotes/origin/*:refs/heads/*' --tags
```

Don't use `git push --mirror` here, as this page said until v0.1.27. The restored folder is a clone:
it has the default branch as its own and the others as `origin/<branch>`. `--mirror` sends them under
that name, so the new host shows one branch and doesn't mention the rest. If you moved a repository
that way, run the two lines above and the other branches appear.

LFS files go up with the push. If the host says some are missing, run `git lfs install --local` in
the folder and push again.

## Restoring a whole org

For a full DR event, drive the per-repo restore from the run-manifest. It lists every repository
the run covered. Pull a copy to read the slugs from, then restore each one the run copied with
`--manifest`, and do step 5 per repository:

```sh
key=github.com/acme/manifests/20260601T020000Z.manifest.json
aws s3 cp "s3://my-worm-bucket/$key" manifest.json
jq -r '.repos[] | select(.status == "success") | .slug' manifest.json |
  while read -r slug; do
    gitdr restore --config config.yaml --manifest "$key" --repo "$slug" --out "./restore/$slug"
  done
```

The local copy is only a list. Each `gitdr restore` fetches the manifest again and verifies it
before it trusts any of it.

A repository the run skipped has no copy in that run. Its `reason` says why, and
`unchanged since <date>` says when the copy it relies on was made. Restore that copy with the
manifest of the run that made it, which a drill report of this run names as the repository's
`copyManifestKey`. Restore is independent per repo, so it parallelizes safely.

## What restores faithfully, and what doesn't

- Faithful: all git history, branches, tags, and LFS blobs. This is a true mirror.
- Audit and reference only: the `*.meta.json` (issues, PRs/MRs, comments, labels,
  milestones, releases). No tool can replay these into a VCS with the original numbers,
  authors, timestamps, or cross-references. Treat recovered metadata as a read-only record,
  not a re-import.

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `verify` reports a checksum failure | Object was altered or truncated at rest, and no version of it is the one gitdr stored. Restore from an earlier good run, then investigate the bucket. |
| `verify` says `written over` or `deleted`, and that what gitdr stored is still there | Somebody else wrote to the bucket. The copy still restores, see "If somebody wrote over the copy". |
| `restore` says the `.sha256` file holds no checksum | gitdr v0.1.22 to v0.1.28 wrote it so for some repositories with LFS objects, the ones whose bundle is smaller than both the `.lfs.tar` and the `.meta.json`. The bundle is not affected, and `verify` passes. Set `manifest.publicKeyPath` and restore with v0.1.28 or later, which checks the bundle against the signed manifest. |
| `restore` fails decrypting | Wrong or missing `GITDR_ENCRYPTION_KEY`. It must be the KEK used at backup time. |
| `git bundle verify` fails | Bundle is corrupt. Restore the same repo from a different run or date. |
| Access denied listing or getting | Restore credential lacks read on the bucket or prefix. |
| Can't find the date | Backups are dated by run. List the repo prefix to see available dates. |
| `restore` fails with `no signed manifest records ...` | Without `--manifest`, restore looks for the run's manifest in the repository's namespace, each namespace above it and `{host}/manifests/`, among runs that finished on `--date` or the next day, and the error lists where it looked. A manifest gitdr v0.1.19 or older filed under another namespace, or one from a run that finished more than a day after the copy, is not found that way. Pass `--manifest <key>` with the key backup printed, or find it as in step 1. If warnings above the error say manifests did not verify, point `manifest.publicKeyPath` at the key that signed this backup. |
