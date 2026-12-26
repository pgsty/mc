# Changelog

## RELEASE.2026-12-26T00-00-00Z — 2026-12-26

The package version is `20261226000000.0.0`.

- Update the upstream S3 SDK to `a625da073cc5` to preserve standard object
  headers and user metadata that share a name.
- Select silo-pkg v3.17.6 and refresh Go dependencies. Test the client
  against SILO 20261216. The executable remains `mcli`.

## RELEASE.2026-12-16T00-00-00Z — 2026-12-16

The package version is `20261216000000.0.0`. Check [GitHub Releases](https://github.com/pgsty/mc/releases)
for published builds.

### Before upgrading

- Review whole-site `mirror --remove` with `--dry-run`. The preview now lists
  every version and delete marker it would purge from a destination-only
  bucket, followed by the bucket itself. Excluded versions keep their bucket.
  Use a fresh inventory after upgrading both SILO endpoints and mcli.
- Reciprocal live mirrors use the source identity to avoid replaying their
  own changes. Grant `s3:ReplicateObject` and `s3:ReplicateDelete` on the
  destination keys, including all keys for whole-bucket operations.
- Removing all event notifications for a bucket requires an explicit
  unfiltered `--force`. Review scripts that previously omitted this option.

### Transfers and listings

- Start watch subscriptions before the initial mirror inventory. One-way
  S3-to-S3 `mirror --watch --overwrite --remove` resumes with a fresh scan
  after a negotiated peer interruption. Check other modes separately after
  an interruption. Keep existing objects when a listing is inconsistent.
- Reject overlapping removal roots and colliding copy or move destinations.
  Keep nonempty directories out of local removal previews. Recheck the source
  before deleting it on a move and report the bytes actually copied.
- Preserve literal keys, version-specific metadata, tags and explicit
  checksums across copy paths. Use conditional writes for create-only copies
  and keep destination retention rules separate from source settings.
- Resolve historical versions consistently for `stat`, `du`, `find`, tagging,
  retention and legal holds. Report partial walk, restore, undo and diff
  failures. Keep lifecycle size bounds when editing tags or prefixes.
- Report active pools without a decommission error, handle incomplete pool
  responses and keep decommission discovery read-only.
- Use Go 1.27.5 and silo-pkg v3.17.5. Update x/crypto to v0.62.0, x/net, x/sys, x/term,
  x/text, x/mod and x/tools. Normalize archive ownership and timestamps so
  SILO can pin the resulting Linux archives.
- Allow the source-built scratch image to start without a runtime-provided
  home directory, including when run as a numeric user.
- Update klauspost/compress to v1.21.0. Refresh the Go and UBI 9 image
  digests and build packages with GoReleaser v2.20.6 and nFPM v2.49.2.

## RELEASE.2026-12-07T07-00-00Z — 2026-12-07

Package version: `20261207070000.0.0`. Publication status and artifacts are
listed in [GitHub Releases](https://github.com/pgsty/mc/releases).

- Update the shared policy library to silo-pkg v3.17.3, rejecting ambiguous
  wildcard resources on policy writes while failing closed on stored ones and
  preserving explicit S3, S3 Tables, and KMS resource isolation across
  `NotAction` statements.
- Preserve raw relative S3 object keys (including URL-shaped keys, leading and
  repeated slashes, and decomposed Unicode sequences) during `mirror` byte-order
  comparison, destination path construction, and recursive `cp`, preventing
  out-of-order merge deletions (`mirror --remove`) and unintended overwrites.
- Treat unreadable or I/O-failing source symlink targets as scan errors in
  `mirror` while keeping dangling source symlinks as occupied names so backups
  are never silently deleted.
- Extend `mirror --watch` baseline barriers, name-collision checks, and
  exclusion tracking to watch runs without `--remove`, serialize local
  destination watch updates across rapid writes, and resolve symlinked source
  watch roots on macOS via relative paths.
- Open stage markers read-write before acquiring exclusive `flock` locks on NFS,
  reclaim interrupted same-host lockless staging directories when no original
  file was claimed, fall back to anchored atomic rename after `Lstat`
  verification on filesystems without hard links or no-replace rename (such as
  macOS exFAT), open Windows target identity handles with `FILE_SHARE_DELETE`
  and 128-bit `FileIdInfo`, and emit `--json` mirror success receipts only
  after destination publication succeeds.
- Recheck active batch job definitions during `batch status` live observation so
  canceled jobs exit cleanly, and verify terminal live metrics carrying lock
  skip counters against persisted job status.
- Reject S3 object and prefix targets during `rb` preflight even with `--force`,
  allow tenant-qualified bucket names (`tenant:bucket`) in S3 removal preflight,
  reject `alias/.` ambiguity, and report S3 `mirror --remove` deletion events in
  text output.
- Apply target custom CAs, `MinVersion: TLS1.2`, `--conn-read-deadline` /
  `--conn-write-deadline` (both root and subcommand flags), and endpoint-scoped
  `--insecure` across direct TLS and HTTP/HTTPS `CONNECT` proxies, isolate peer
  certificate trust per alias, redact URL fragments, malformed queries, and
  verbose trace form bodies, preserve `UploadId` receipts on `rm --incomplete`,
  and reload configuration when `-C` / `--config-dir` is passed after a
  subcommand.

## RELEASE.2026-12-07T00-00-00Z — 2026-12-07

Package version: `20261207000000.0.0`. Publication status and artifacts are
listed in [GitHub Releases](https://github.com/pgsty/mc/releases).

- Update the shared policy library to silo-pkg v3.17.2.
- `ls --sort=size` lists objects in descending size within each target. Equal-size rows
  retain their listing order. Sorting buffers all matching rows for that
  target. A failed page can produce an error and sorted partial results
  before the command exits 1. Ordinary `ls` continues to stream.
- Nested commands now honor a global `--json` when stdout is redirected.
  Commands such as `support perf` write one result per line. Policy and
  template exports keep their document formats. Structured command errors
  retain numeric values in the JSON cause.
- The shared `--api-key` flag and `_MC_SUBNET_API_KEY` are accepted for
  compatibility. SUBNET online operations were already disabled in the
  November release. Support diagnostics and reports continue to run locally
  against the selected deployment.
- `batch status` keeps watching when a saved running state is newer than a
  completion or failure report. Live progress and detailed final results
  continue to display as they arrive.
- `mirror` preserves empty local directories as S3 directory markers and
  recreates them when copying back to a filesystem.
- The default `support perf ALIAS` suite skips the network test on a structured
  HTTP 501 `NotImplemented` response. It also skips the drive test when the
  complete stream reports only per-drive `not implemented` errors with zero
  throughput, as on Darwin SILO. Explicit `net` and `drive` tests return 1
  for those outcomes. A partial measurement or a different drive error still
  contributes to a failed suite. Text output includes any nonzero read or
  write rate received from a drive alongside its error.
- For scripts, `support perf --json` writes one document per test in execution
  order and creates no ZIP. Each skipped test has a `skipped` string. The
  drive document retains per-drive details. The text report's ZIP joins all
  skip reasons in the same string with `; ` and preserves measurements and
  errors from other tests. The suite exits 0 when every test succeeds or is
  skipped, and 1 on a measurement failure.
- A named perf test requires an alias. For an alias named `client`, use
  `support perf client/` for the default suite or `support perf client client`
  for the upload test. A failed optional cluster metadata request omits
  `cluster.info` from the ZIP and leaves the benchmark results available.
- Recursive `rm` again removes independent keys when S3 rejects a protected
  object. Text and JSON errors identify the rejected key
  and its version ID when present. A failed delete request stops further
  batches. Success receipts preserve the acknowledged S3 key, including
  trailing and repeated slashes. Namespace preflight validates resolved S3
  target scope across platforms before issuing requests, and `rm --purge --fake`
  previews prefix purges without deleting.
- Plain `rb` uses a non-recursive bucket deletion or a local directory removal,
  and resolves every target client during preflight so invalid aliases or
  namespace root guards abort before any earlier target is removed. Relative
  local directories (including `./<alias>`) stay local while filesystem roots
  and parent-only relative paths (`.` / `..`) are refused; S3 empty bucket
  names, malformed leading slashes, URI suffixes, and parent climbs to `/` are
  rejected across Unix and Windows separators.
  If another writer adds an object, or the bucket still has versions or delete
  markers, the command exits with an error and preserves the data. Scripts
  that intend to remove contents must pass `--force`. Removing an entire S3
  alias also requires `--dangerous`.

- `mirror --remove` finishes its object comparison before applying the queued
  copies and deletions. A truncated object listing discards that comparison.
  Large plans use temporary disk space. When mirroring an alias root, mcli
  reconciles buckets first. A bucket retained by an exclusion keeps its
  historical versions and delete markers. When purging a whole orphan bucket,
  mcli can remove unlocked versions before returning an Object Lock error.
- With `--remove`, if an excluded name and a selected name refer to the same
  local backup, mcli preserves it and returns 1 on a conflicting overwrite or
  file-to-directory replacement.
  Repeated uploads from a normalization-insensitive filesystem reuse an
  equivalent Unicode spelling already present in S3. Distinct S3 keys that
  would map to one local source entry cause a conflict.
- Ordinary local downloads stage under the signed recovery marker lock and
  publish exclusively. Retrying a local download (including copy-only retries)
  reclaims abandoned, marked staging files (including delete-pending staging
  ancestors on Windows) before listing entries, preserves configured
  target-root directory symlinks while verifying directory identity, keeps
  unsigned empty shells out of removal inventories, and rechecks previously
  listed user entry identities before removal.
- When downloading to a filesystem, a nonempty S3 key ending in a slash
  cannot be represented as a directory. Mirror reports the conflict and
  keeps the local backup. Replacing a file with a populated directory
  requires a rename that refuses to overwrite a concurrent save. On FreeBSD,
  NetBSD, OpenBSD, Solaris, and filesystems that lack that operation, mirror
  reports an error and leaves the original file in place.

## RELEASE.2026-11-12T00-00-00Z — 2026-11-12

Package version: `20261112000000.0.0`. Publication status and artifacts are
listed in [GitHub Releases](https://github.com/pgsty/mc/releases).

- Adopt silo-pkg v3.16.1 with strict JSON policy decoding in
  `policy.ParseConfigStrict` and `policy.ParseBucketPolicyConfig`.
- Allow explicit empty policy documents (`{}` or `{"Statement":[]}`) when
  resetting inline policies in `admin accesskey edit --policy`,
  `idp ldap accesskey edit --policy`, and `idp openid accesskey edit --policy`,
  while rejecting unknown fields and non-object inputs (`#78`).
- Require Go 1.27.4 across source, CI and the development build image.
- Update the Go base libraries, grpc-gateway to v2.33.0, gRPC to v1.85.0,
  go-humanize to v1.1.0, compress to v1.20.4, and terminfo to v1.2.1.
  Retain the existing crypto/minio-go commits, gjson/pretty output, and
  systemd, terminal-width and tablewriter compatibility selections.
- Update GoReleaser to v2.20.1 and refresh the pinned container bases.
- Keep intentionally misspelled policy fields in negative tests while
  excluding those two fixtures from the spelling linter.
- Use explicit shell exit codes in Linux process-status tests so GNU and
  BusyBox utility differences do not affect the result.

## RELEASE.2026-11-09T00-00-00Z — 2026-11-09

Package version: `20261109000000.0.0`. Publication status and artifacts are
listed in [GitHub Releases](https://github.com/pgsty/mc/releases).

- Adopt silo-pkg v3.16.0 with cpuid/v2 v2.4.2 and YAML v3.0.6. Retain
  Go 1.27.3 across source, CI and build images, the existing upstream minio-go
  commit, and the systemd, terminal-width and tablewriter compatibility pins.
  The x/net v0.62.0 and x/crypto security floors are included in this version.
- Update gjson to v1.20.1 to preserve UTF-8 characters following malformed
  emoji input.
- Expose paused and complete-with-skips batch states, pause reasons and skip
  counters. Use complete live details when available, including explicit zeros;
  otherwise refresh saved details periodically and at completion. Report
  `detailsUnavailable` when terminal details cannot be confirmed.
- Keep observing healthy running or paused batch jobs after saved-status polls.
  Preserve live progress counters, report a saved terminal result promptly, and
  reject stale terminal snapshots after a metrics disconnect.
- Validate `od` operands, zero part sizes, negative sizes and arithmetic overflow
  before modifying the target. Handle empty copies without invalid rate output.
- Format heal progress through EiB, baseline the first drive I/O sample instead
  of presenting cumulative counters as an interval, and retain fractional site
  speed-test durations.
- Keep `rm --purge --dry-run` read-only and enforce namespace removal protection
  for every command-line and stdin target. Retain permission failures in the
  final exit status while continuing independent removals.
- Resolve each source alias independently for multi-source `cp` and `mv`, and
  reject moves onto the same resolved object, filesystem path, symlink or
  hardlink before transferring or deleting that source. Also reject ambiguous
  same-key moves through endpoint names sharing an IP address and port. An
  endpoint reached through an HTTP proxy that local DNS cannot resolve is not
  refused for that reason alone.
- Download the requested `od` multipart sequence instead of repeating the last
  part, and close opened part readers on completion or failure.
- Propagate copy and move preparation failures to the final exit status. Keep
  copy counters race-free, report accurate monotonic JSON totals, and drain
  workers on cancellation while retaining bounded streaming queues.
- Apply explicit `--tags` to server-side and streaming copies and moves,
  including with `--preserve`; an explicit empty value clears tags. Reject
  malformed `--attr` before starting a copy or move instead of silently dropping
  every attribute, and ignore empty entries such as a trailing semicolon.
- Generate executable POSIX-shell `share upload` commands by quoting complete
  arguments and uploading policy fields as literal form values.
- Decode IAM import failure details without replaying a failed V2 import through
  the legacy API. Return nonzero for failed IAM entities and bucket metadata
  imports while preserving their detailed reports.
- Retain WORM protection errors in the final status of batch removals while
  continuing to remove independent, unprotected objects.
- Allow non-root container UIDs without a passwd entry to use the default
  configuration directory by pre-creating `/.mc` with sticky writable
  permissions. Root retains `/root/.mc`; `--config-dir` and `MC_CONFIG_DIR`
  still take precedence. Persistent and read-only-rootfs deployments should
  mount a writable configuration directory.

**Script compatibility:**

- Partial copy/move preparation failures, removal permission or WORM failures,
  and IAM or bucket metadata import failures that previously returned 0 now
  return 1. `cp` and `mv` continue processing independent sources after a
  preparation error, including sources appearing later in the argument list.
  A partially failed `mv` may therefore have moved and deleted those sources.
  Successful operations are not rolled back.
- Per-object `cp --json` / `mv --json` start records report cumulative prepared
  counts and bytes in `totalCount` and `totalSize`, in dispatch order. These
  fields grow as listing proceeds; they are not a fixed final workload or a
  completion percentage denominator. Start records do not confirm completion.
  Inspect the final exit status, error records and final byte summary.
- Generated `share upload` commands use POSIX single quoting and
  `--form-string` for text fields. After replacing placeholders with correctly
  quoted values, execute the command in a POSIX shell; a command stored in
  `upload` can be run with `sh -c "$upload"`. Expanding `$upload` as a command
  performs word splitting without interpreting its quotes and is no longer
  supported. Windows users need a POSIX shell such as Git Bash or WSL, rather
  than pasting this output into `cmd.exe`.
- Malformed `--attr`, such as a key without a value or an unterminated quote,
  fails `cp` and `mv` before any transfer; previously the copy proceeded
  without any of the requested attributes. Empty entries, such as a trailing or
  repeated semicolon in `--attr 'key=value;'`, are ignored by `cp`, `mv`,
  `mirror` and `pipe`; `mirror` and `pipe` previously rejected them.
- Legacy IAM fallback requires the explicit server error `NotImplemented` or
  `XMinioAdminVersionMismatch`. Other HTTP, transport and decoding failures do
  not trigger a second import.
- The move guard treats overlapping endpoint IPs as ambiguous, honoring
  `--resolve`. Distinct virtual hosts sharing an IP and port can therefore be
  rejected for the same bucket/key. Establish that the stores are independent
  before copying, verifying and removing explicitly; matching bytes through
  two aliases alone do not establish independence. Different IPs, ports,
  proxy routing, virtual-host addressing or changing DNS can still hide a
  shared backend. Use consistent endpoint URLs for aliases to the same store;
  the client cannot infer arbitrary backend identity from endpoint names.
  The guard resolves endpoint names locally. A direct endpoint that cannot be
  resolved is refused; an endpoint reached through `HTTP_PROXY` or
  `HTTPS_PROXY` that local DNS cannot resolve is compared by name only, because
  the proxy performs that resolution.

A retrieved complete, complete-with-skips or failed batch result exits zero;
scripts must inspect the status and skip counters for the job outcome. Paused
jobs remain observable and are not terminal. Extended details require a server
that supplies them.

## RELEASE.2026-10-26T00-00-00Z — 2026-10-26

Package version: `20261026000000.0.0`. Publication status and artifacts are
listed in [GitHub Releases](https://github.com/pgsty/mc/releases).

- Isolate S3 and administration clients by their complete identity and connection
  configuration. Pin credential sources across refreshes, preserve token-file
  rotation, and keep trust, proxy, resolver and header settings separate.
- Consume resync JSON status streams synchronously. Stop observation at Completed,
  Canceled or Failed, emit a result for disabled replication, and avoid throughput
  overflow for large object counts.
- Return nonzero for partial resync start/cancel failures, retaining the original
  JSON response and bucket error details. Successfully querying a failed or
  canceled job still exits zero.
- Keep observing batch jobs when live metrics are missing, emit a `pending` JSON
  state and use bounded persisted-status fallback. A 30-second telemetry gap and
  10-second status requests bound failure handling; cancel workers on exit.
- Use silo-pkg v3.15.2 and upstream minio-go
  `v7.4.2-0.20261025165926-320af050c445`. Removing bucket replication now accepts
  HTTP 204 as well as HTTP 200 while retaining errors such as AccessDenied.
- Use GoReleaser 2.19.0. Keep Go 1.27.3 and the existing output-format,
  Unicode-width and NetBSD compatibility selections. This update adds no new
  CVE fix; the earlier security updates remain included.

The new `pending` status and nonzero partial-mutation exit are intentional script
compatibility changes. Other command output, region precedence and S3 APIs retain
their existing behavior. These fixes do not require a Server protocol change.

## RELEASE.2026-10-25T00-00-00Z — 2026-10-25

Package version: `20261025000000.0.0`. GitHub assets and Docker Hub images
published on 2026-10-25. Release and `latest` images cover Linux amd64/arm64.
[GitHub release](https://github.com/pgsty/mc/releases/tag/RELEASE.2026-10-25T00-00-00Z) ·
[English release notes](https://silo.pgsty.com/blog/release/mcli-20261025/) ·
[中文发布说明](https://silo.pgsty.com/zh/blog/release/mcli-20261025/).

- Honor the optional `region` field persisted in alias configuration. Region
  selection follows `MC_REGION`, `AWS_REGION`, then the alias; an unset region
  still uses bucket-location discovery. Keep cached clients separate when their
  signing regions differ. This does not add an `alias set --region` flag.
- Package Windows amd64/arm64 archives as ZIP; Linux and macOS keep tar.gz.
  Validate archive formats, bundled documentation, and checksums in release CI.
- Clarify help for disabled server updates and SUBNET operations, improve SQL
  examples, and show SILO documentation and issue links in top-level help.
- Return a nonzero exit status when `admin info --json` fails, including access
  denial, while preserving its JSON error record for scripts.
- Build with Go 1.27.3, including the CVE-2026-111943 certificate-trust fix.
  Apply the native certificate blocklist mitigation to release container roots.
  Refresh Prometheus, etcd, gRPC, JWX, JSON, and terminal dependencies while
  retaining the systemd portability and terminal-width compatibility pins.
- Update silo-pkg to v3.15.1, aligning its minio-go dependency with this client
  and retaining the Go 1.27.3 maintenance updates, v3.14.3 policy evaluation
  improvements, and authorization behavior.
- Update upstream minio-go to `v7.4.2-0.20261020194015-ab93db7ba435`, a pinned
  upstream commit after v7.4.1, not a released v7.4.2. Reject truncated streams
  before uploading a short multipart part and abort the failed upload. Report
  a failed single-delete fallback only once for keys containing XML control
  characters. The SDK also fixes ReadAt EOF/negative offsets and read/seek bounds
  after Stat; parallel SDK GET remains opt-in and is not enabled by this update.

These changes do not require a coordinated Server or Console release.

Interrupted CLI uploads can leave incomplete multipart uploads, as in 20261018.
SIGINT exits with status 130 without exposing a completed object; use
`mcli rm --incomplete --recursive --force ALIAS/BUCKET/PREFIX` when cleanup is
needed. A mid-body download interruption returns failure; retry the command.

## RELEASE.2026-10-18T00-00-00Z — 2026-10-18

Package version: `20261018000000.0.0`. GitHub assets and Docker Hub images
published on 2026-10-17. Release and `latest` images cover Linux amd64/arm64.
[Release notes](https://silo.pgsty.com/blog/release/mcli-20261018/).
[Changes since 20260916](https://github.com/pgsty/mc/compare/RELEASE.2026-09-16T00-00-00Z...RELEASE.2026-10-18T00-00-00Z)

- Update silo-pkg to v3.14.2 and upstream minio-go to v7.4.1. Failed multipart
  uploads are cleaned up after cancellation, retention timestamps are sent in
  UTC, and STS duration requests are preserved. Existing copy error and
  checksum handling is retained. Parallel SDK GET and ComposeObject remain
  opt-in; this update does not enable them in mcli.
- Build and test with Go 1.27.2. Refresh Go x/* modules, compress v1.20.3,
  msgp v1.6.5 and the etcd clients v3.7.2. Update golangci-lint to v2.15.0,
  govulncheck to v1.9.0 and gofumpt to v0.12.0.
- Update fwd to v1.2.1 to preserve bytes returned together with a read error
  and correct Skip offsets and fallback behavior on pipes. Update cpuid to
  v2.4.1 for CPU cache identification fixes.
- Refresh the pinned UBI 9 release images and use nFPM v2.48.0 for its security
  dependency updates and RPM/APK packaging fixes. Use GoReleaser v2.18.3 for
  secret redaction, archive error handling and Draft release fixes.

The go-systemd v22.6.0 portability pin and tablewriter v0.0.5 API remain
unchanged. This release does not require a server or Console upgrade.

## RELEASE.2026-09-16T00-00-00Z — 2026-09-16

Package version: `20260916000000.0.0`.
[GitHub release](https://github.com/pgsty/mc/releases/tag/RELEASE.2026-09-16T00-00-00Z) ·
[Changes since 20260913](https://github.com/pgsty/mc/compare/RELEASE.2026-09-13T00-00-00Z...RELEASE.2026-09-16T00-00-00Z)

- Use silo-pkg v3.14.1 and upstream minio-go
  `v7.3.1-0.20260915093545-32e1f32cb176`. The SDK propagates errors embedded
  in CopyObject HTTP 200 responses so a failed copy cannot authorize `mv`
  to delete the source.
- Report permission failures in `mirror`, including unreadable source files,
  rejected destination writes, and failed local destination removals. Continue
  processing later objects, as before, but return a nonzero exit status when a
  finite mirror finishes with failures. `--skip-errors` is not required to keep
  processing permission failures. Per-object permission failures in watch
  mode do not cancel and restart the entire scan. Listing and watcher
  failures retain their existing cancellation and retry behavior.
- Suppress the final success statistics for failed mirrors. An explicit
  `--summary` still prints statistics; its JSON status is `failure`, and text
  output retains the object error diagnostics before the statistics.
- Keep JSON statistics valid when a fast transfer completes within one clock
  tick, instead of failing to encode an infinite transfer speed.
- Return a nonzero exit status when legal-hold set/clear fails, recursive
  retention set/clear partially fails, or `mv` copies successfully but cannot
  delete a source. Retention failures produce one object diagnostic instead
  of duplicate or misleading URL errors. Successful objects are not rolled back.
- Reject empty retention durations and invalid `find --regex` expressions
  through normal CLI errors instead of panicking.

**Script compatibility:** mirror permission failures, Object Lock failures,
and failed move cleanup that previously returned 0 now return 1. Inspect the
final exit status and error records; existing per-object copy start messages
and progress byte counters are not proof that the operation completed.

## RELEASE.2026-09-13T00-00-00Z — 2026-09-13

Package version: `20260913000000.0.0`. Source:
`4f609a4da3bb8548446715867b68ab6c2d53a097`; Go module version:
`v0.0.0-20260913012246-4f609a4da3bb`.
[GitHub release](https://github.com/pgsty/mc/releases/tag/RELEASE.2026-09-13T00-00-00Z) ·
[Changes since 20260903](https://github.com/pgsty/mc/compare/RELEASE.2026-09-03T07-13-05Z...RELEASE.2026-09-13T00-00-00Z)

- Preserve historical destination versions in `mirror --remove --watch`.
- Make service-restart dry runs report the plan without executing it, and make
  noninteractive restart behavior explicit.
- Return failure for failed transfers and S3 Select errors. Honor an explicit
  checksum on empty uploads and keep `pipe` JSON output under `--quiet`.
- Accept on/off boolean environment values and repair cross-platform CLI/JSON
  behavior. Existing configuration paths and `MC_*` names remain supported.
- Use silo-pkg v3.14.0 directly and upstream minio-go
  `v7.3.1-0.20260910142817-60bd07042d49`. Preserve the policy Deny/NotResource
  and bounded wildcard fixes introduced in pkg v3.13.3. Already-lost policy
  clauses must be recovered from the original policy source.
- Refresh Go x/* modules and the UBI image; build with Go 1.27.1 and scan with
  govulncheck 1.8.0. Retain go-systemd v22.6.0 for NetBSD portability. The scan
  reports no reachable or imported vulnerable package; an unused OpenPGP
  module-only advisory remains.

**Password-policy migration:** pkg v3.14.0 separates ChangeMyPassword from
CreateUser. Keep both actions in the same Deny statement if the previous
combined restriction must survive an upgrade or rollback. Saved policies are
not rewritten. This client release alone does not change a Server's permission
mapping. As of 2026-09-13, matching Server/Console source is merged but not yet
released; the latest Server 20260903 and Console v2.4.0 still use the old mapping.
See the [migration guide](https://silo.pgsty.com/compatibility/password-permissions/)
and [component matrix](https://silo.pgsty.com/compatibility/versions/).

The immutable release has six Linux/macOS/Windows archives, RPM/DEB/APK packages
for both architectures, and checksums (19 assets). Archives and the checksum
manifest have verified build attestations; RPMs carry the PGSTY GPG signature.
The release and `latest` Docker tags resolve to the verified amd64/arm64 manifest
`sha256:aa5cc1401b3e1ab482d215d5717e9e69b4f14970a3656f330ed20a549fe19020`.

Earlier releases: [release archive](https://github.com/pgsty/mc/releases).
