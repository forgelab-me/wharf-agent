# Changelog

All notable changes to `wharf-agent` are documented here. Format loosely follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/); versions match the `vX.Y.Z` git tags that trigger a release build.

## [Unreleased]

## [0.19.0] - 2026-12-18

### Added
- **A volume reports what it is made of.** A `local` volume created with `driver_opts` (`type: cifs`, `nfs`, `tmpfs`, or `none` with `o: bind`) now reports that word as `fs_type` in the volume snapshot, so the controller can show *local (cifs)*. Only the type leaves the host: `o` and `device` hold user names, passwords and addresses, and are not sent. Read from the engine API's volume list; the `docker volume ls` fallback has no options, so it reports none.

## [0.18.1] - 2026-12-18

### Changed
- **`build:` services are now built by BuildKit.** The image includes the `buildx` plugin (`docker-cli-buildx`), so Compose no longer falls back to the classic builder (*buildx Docker CLI plugin not found*) and the BuildKit-only features of a Dockerfile work: `build.secrets` (the way to pass a real secret to a build, without it staying in the image history), `RUN --mount=type=secret|cache|bind`, `ssh`, additional contexts, multi-platform. Tried from the new image against a real Docker Engine: a build with `build.secrets` and `RUN --mount=type=secret`, then the pull, build and `up` sequence of a deploy, then a changed file picked up at the next one. The build still runs in the host daemon's own BuildKit; nothing is installed on the host.
- **What to expect.** The image is larger: 107 MB before, 182 MB now (the plugin alone is 75 MB). The deployment log shows BuildKit's step-by-step output instead of the classic builder's, and the first deploy of a `build:` service after the upgrade rebuilds it from scratch, the two builders not sharing a cache. A stack without `build:` is not affected.

## [0.18.0] - 2026-12-18

### Added
- **A service with `build:` is built at each deploy.** `docker compose up` only builds an image that does not exist yet, so a changed Dockerfile or source file was never picked up: the container was recreated from the image of an earlier deploy. When the compose file has at least one service with a `build:` section, the agent now runs `docker compose build --pull` before `up`, and puts its output in the deployment log. A failed build fails the deploy **before** any container is recreated, so what is running stays as it is. The image is built on the host that deploys and stays there (no registry push, no separate build object: the compose file in the repository says what to build). The `.env` is still present during the build, so a `${VAR}` in `build.args` is resolved. Applies to Git stacks (the Dockerfile and its context are in the clone); on a local stack only a remote build context (a Git URL) can work. Checked against a real Docker Engine: a file changed between two deploys is picked up with the build step, and is not without it; and `docker compose build --pull` runs from the agent's own image (classic builder, see below).

### Changed
- For a stack with `build:`, the pre-`up` pull only names the services without `build:`, and is skipped when there is none, instead of trying the registry for an image that only exists here. A stack without any `build:` runs exactly the same commands as before.

### Known limits
- **The classic builder.** The agent image has Docker Compose but not the `buildx` plugin, so Compose builds with the classic builder and says so in the deployment log (*buildx Docker CLI plugin not found: falling back to the classic builder*). The build works, but the BuildKit-only features do not: `build.secrets`, `RUN --mount=...`, `ssh`, additional contexts, multi-platform. A Dockerfile that uses one fails with *the classic builder doesn't support secrets*. Adding `docker-cli-buildx` to the image enables them (tried: a build with `build.secrets` and `RUN --mount=type=secret` then succeeds); it is not done in this version.
- A build argument ends up in the history of the image, so a real secret should not be passed as `build.args`. Until the image has buildx there is no way to pass a build secret.
- A service that gets its `build:` from `extends` is not seen and keeps Compose's own build-if-missing behaviour.

## [0.17.1] - 2026-12-14

### Fixed
- **A stack whose first compose file is in a sub-folder got none of its secrets.** The agent wrote the `.env` and the `secrets/` folder at the root of the clone, but Docker Compose takes the folder of the first `-f` file as the project folder, and reads `.env` and resolves `./secrets/KEY` from there. With a compose path such as `node1/node.yaml,compose.yaml` (or a single `deploy/compose.yaml`), an `environment:`-sourced secret was *not set* when the container started (`environment variable "X" required by secret "…" is not set`), a `${KEY}` came out empty and a `file:` secret had no file to mount. Both are now written, and the `.env` removed after `up`, next to the first compose file, as the documentation says. A repository whose compose file is at its root is unchanged.

## [0.17.0] - 2026-12-08

### Added
- **Removing the locks of a repository.** A new quick action, `backup_unlock`, runs `restic unlock` in a helper: it removes the locks restic considers stale (no refresh for 30 minutes). With `unlock_all` it runs `restic unlock --remove-all`, which also removes the live ones. An interrupted `forget --prune` (an agent restart, a helper stopped after its grace period) left an exclusive lock that nothing removed, and every later test, backup or restore failed with *the repository is locked by another operation*: a helper container has a new host name each time, so restic never recognizes its own dead locks.

### Changed
- The *locked by another operation* message now says what to do when no run is in progress.

## [0.16.0] - 2026-12-07

### Added
- **Listing and streaming the content of a snapshot.** Two new actions, `backup_ls` and `backup_dump`, read a restic repository without writing to it. `backup_ls` answers in the reply with one folder of one volume (restic's `ls --json --long`, only the direct children, the first 2000 and a note when there are more). `backup_dump` accepts at once and then runs `restic dump` (a file as it is, a folder as `tar` or `zip`), piping its output into a request to the controller's `/agent/backup-downloads/{id}` as it is produced, so a file of any size passes through with no copy on the host. The snapshot is opened as `<id>:/volumes/<volume>`, which confines every path to that volume, and a path with `..`, a control character or no leading `/` is refused before restic is called. Nothing is on a command line that was not before. A restic that fails before its first byte is reported as a message (*that file or folder is not in this snapshot*, a wrong repository password, a certificate…); one that fails later breaks the request, so the controller cuts the download. A controller that stops reading stops restic and removes its container, instead of leaving it blocked on a full pipe. Two downloads at most at once. Needs controller 0.33.0 to be used.
- **A path that is not in a snapshot is said so** (*that file or folder is not in this snapshot*) instead of restic's own message.

### Fixed
- **A certificate restic cannot verify is explained.** restic reports a TLS failure either as retry lines or, for the bucket check of `init`, as a single fatal error with no retry line, which the retry-line translation of 0.15.0 never saw: the page showed `restic failed (exit 1): Fatal: … x509: certificate signed by unknown authority`. It now says *the endpoint's certificate is not trusted: paste the CA that signed it…* (and, when the CA is already there, that the host may be reaching another server than the one meant, such as a name with a public and a private address), or that the certificate does not cover the address, or that it is expired or not valid yet.

## [0.15.0] - 2026-12-06

### Added
- **S3 as a backup destination.** A backup request whose destination has `kind: "s3"` (`endpoint`, `bucket`, `region`, `access_key`, `secret_key`, `ca_pem`, and `subdir` as the prefix) is run through restic's own S3 backend: the helper container gets `RESTIC_REPOSITORY=s3:<endpoint>/<bucket>/<prefix>/<host>` and `AWS_ACCESS_KEY_ID` / `AWS_SECRET_ACCESS_KEY` by name (`-e NAME`, the values live in the docker CLI's environment, never on a command line), and **no share volume is created**: there is nothing to mount, so a host needs nothing but a route to the endpoint. A private CA (`ca_pem`, public data) is written to a file inside the helper, which then runs restic with `--cacert`. The secret key is scrubbed from everything the agent reports or logs. A destination without `kind` is a SMB share, exactly as before; the SMB code path is unchanged. Tested against a real versitygw, over plain HTTP and over HTTPS with a private CA. Needs controller 0.30.0 to be used.
- **A wrong key, a missing bucket or an unreachable endpoint is reported in seconds.** restic retries a failing S3 request for fifteen minutes. The commands that open or create the repository (`cat config`, `init`) are now stopped after three retries and what restic last said is turned into a sentence: *the endpoint refused the secret key*, *does not know this access key*, *the bucket does not exist (initializing the repository creates it)*, *the keys are not allowed to use this bucket*. A backup, restore or retention run is not cut short: a network blip in the middle of a long transfer still gets restic's patience.
- `restic init` on an S3 destination creates the bucket when it is missing, as restic does.

### Notes
- There is no write probe on an S3 destination (the share check writes and removes a file). The test reads the repository's config, which proves the endpoint, the TLS chain, the keys and the bucket; a key that may read but not write is found by the first initialization or backup.

## [0.14.0] - 2026-12-06

### Added
- **Several compose files.** A deployment command's `compose_paths` lists the compose files of a Git stack; every deploy, pull and teardown passes them to `docker compose` as `-f a -f b`, in order. The first file is the project folder (`secrets.refs.yaml`, `secrets.enc.yaml`, `*.wharf.tmpl` and `./secrets/KEY` are looked for there). What the agent reports to the controller for the deployment is the single file as it is, or, for several, a merged reading copy (maps merged, later values replacing earlier ones, a service's labels merged key by key, no interpolation, so no secret value can reach it); docker compose itself always gets the real files. A controller older than 0.29.0 sends only `compose_path`, which works as before. Needs controller 0.29.0 to be used.

## [0.13.0] - 2026-12-06

### Added
- **The agent now reads its host's `docker events` for what they say, not only as a signal that something changed.** It keeps the container events worth a journal entry — out of memory, crashed (died with a non-zero code without a kill before it), exited, stopped (a die right after a kill: `docker stop`, `compose down`, a redeploy), started, unhealthy, healthy — and sends them to the controller in a new `events` message, grouped over 300 ms. They are queued in memory (1 000 at most, oldest dropped) while the tunnel is down and sent on reconnection; if the `docker events` stream itself ends, it is restarted with `--since` the last event seen. Needs controller 0.28.0 to show anything: an older controller logs the message as unknown.
- **Auto-heal.** A container carrying the label `wharf.heal: restart` is restarted when it turns `unhealthy`, after checking with `docker inspect` that it still exists and is still unhealthy. `wharf.heal.max: N` (1–100, default 3) caps the restarts per 30 minutes: past it the agent stops and reports `heal_gave_up` once. Events older than two minutes (a replay) never trigger a restart. Works with the tunnel down or the controller stopped, since the decision is made on the host. A restart only: the container is never recreated.

### Changed
- The `docker events` watcher lives for the whole process instead of one tunnel connection, so an auto-heal does not stop when the tunnel drops. The state resync is unchanged.

## [0.12.1] - 2026-12-02

### Added
- **A warning when a secret file has no secret behind it.** A compose file that reads `file: ./secrets/API_PFX` while the stack's variable is called something else (`SENTINET_API_PFX`, say) used to deploy up to the container that needs the file, where Docker refused with `bind source path does not exist`, after the containers recreated before it had already been stopped. The deploy output now starts with `warning: the compose file reads ./secrets/API_PFX, but the stack has no secret named API_PFX`, followed by the names the stack does have (names only, never a value). It is a warning, not a refusal: a deploy is never stopped by it, and a file that the repository ships itself, or a path with a `$` that Compose substitutes, is left alone. Applies to Git and local stacks.

## [0.12.0] - 2026-12-02

### Added
- **Binary secrets.** When the controller marks a resolved secret as a file (the `binary` field of its answer to `/agent/resolve`, set for a PKCS#12 certificate read with `ref+infisicalcert://`), the agent writes the decoded bytes in `secrets/<KEY>`, mode 0600, instead of the base64 text. A value that is not valid base64 fails the deploy with the key's name, never its content. Everywhere else the value stays the text it was sent as: in `.env`, and in a `*.wharf.tmpl` template, it is the base64, which is all a variable can hold. A controller that sends no `binary` field (every version before 0.23.0) behaves exactly as before. Needs controller 0.23.0 to have any effect. See [Infisical Certificate Manager](https://wharf.forgelab.me/guide/infisical-certificates).

## [0.11.0] - 2026-12-01

### Added
- **Config file templates.** A Git stack can keep a config file that needs a secret in the repository with placeholders: `config/app.json.wharf.tmpl` is rendered at deploy time into `config/app.json`, next to it, with the stack's own variables (`${NAME}`, or `${NAME|json}` to escape the value for a JSON string; `$${` for a literal `${`). Strict like `secrets.refs.yaml`: an unset variable, a malformed placeholder or an unknown filter fails the deploy with every problem listed by file and line (never a value), and nothing is written unless every template is clean. The rendering happens before `.env` and `secrets/` are written, so a failed deploy leaves none of them. A symlinked or oversized template, or a rendered file that would replace one of the repository's, is refused. Only the `.wharf.tmpl` suffix counts, so a repository's own `.tmpl` files are never touched. A repository without such a file behaves exactly as before. A rendered file keeps its template's permissions. See [Config templates](https://wharf.forgelab.me/guide/config-templates).

### Security
- The image is built with Go 1.27.4 instead of 1.27.2. Go 1.27.4 carries twelve security fixes: an HTTP/1 server crash in `net/http` (a race in `MaxBytesReader`'s header handling) and eleven issues in the toolchain at build time, mostly around cgo. The agent runs no HTTP server and is built without cgo, so none of them reached it directly; the update keeps its binary off vulnerability scanners' lists. See the [Go 1.27.4 announcement](https://groups.google.com/g/golang-announce/c/iY8TY0wWgbM/m/KsU1KfWgAQAJ).
- The image is built on Alpine 3.24.4 instead of 3.24.2, which brings the package security updates of 3.24.3 and 3.24.4. The openssh advisory of 3.24.4 concerns `openssh-server`, which the image does not install (it only ships the client, for `git`).

### Changed
- The helper container behind the volume browser runs `alpine:3.24.4`, the tag the agent's own image is built on, instead of `alpine:3.24.1`.

## [0.10.0] - 2026-11-04

### Added
- **`--enrollment-token`** (or `WHARF_ENROLLMENT_TOKEN`): the single-use token generated on the controller's Hosts page. With it the agent is approved on first contact; without it, nothing changes and it waits for a manual approval. Needs controller 0.21.0 to have any effect.
- **Certificate rotation, `--rotate-after`** (default 90 days, `0` to disable). Once its certificate is older than that, the agent prepares a new key pair next to the current one, announces only the public certificate to the controller and switches over once the controller acknowledges. The new private key never leaves the host, and an interruption at any step is recovered on the next start. Against a controller older than 0.21.0 the attempt is refused and retried every 10 minutes, harmlessly.

## [0.9.4] - 2026-10-13

### Fixed
- A secret whose value is not a plain word now reaches Compose unchanged. The `.env` Wharf writes for a deploy used to hold values as they were, so a value on several lines (a credentials file, a certificate) kept only its first line, `#` after a space cut the value short, and a `$` was read as a variable or stopped the deploy. Such values are now quoted and escaped; plain ones are written as before.

## [0.9.3] - 2026-10-13

### Security
- The image is built with Go 1.27.2 instead of 1.27.1, which fixes three denial-of-service issues in the standard library (CVE-2026-78667 in `net/http`, CVE-2026-78669 in `net/http`'s HTTP/2 and CVE-2026-97031 in `crypto/tls`). It now ships `pcre2` 10.49 (CVE-2026-103111, an out-of-bounds write) and `docker-cli` 29.8.2 (CVE-2026-92542 and CVE-2026-92543 in the Docker engine's code).

## [0.9.2] - 2026-10-13

### Fixed
- **A memory leak.** Every call to the Docker engine's socket (the live stats of the stacks list, and the volumes report every 45 seconds) left its connection open for good, with two goroutines and their buffers: nothing closed it, neither the agent nor the Docker daemon. The agent grew by a few megabytes an hour and, after about three days, was killed by the kernel for lack of memory, which could freeze a small VM. Each call now closes its connection.
- Opening or downloading a big file from the volume browser no longer loads the whole file into the agent's memory. The agent used to read it entirely, encode it and copy it into the reply before the controller could refuse it, which could take gigabytes and get the agent killed for lack of memory. It now checks the size first and refuses a file over 6 MiB (what the controller's connection carries in one message) with a clear message.

## [0.9.1] - 2026-10-07

### Added
- **The volumes' labels.** The agent reports each volume's labels (read from the Docker engine API, with the CLI as a fallback), so the controller can choose the volumes of a backup job by stack or by label. Its own helper containers and temporary share volume now carry the label `wharf.backup-helper`, not `wharf.backup`, which is the name a user is likely to give their own volumes.

## [0.9.0] - 2026-10-07

### Added
- **Volume backups.** The agent backs up named volumes to a SMB share and restores them into a new volume, when the controller asks. It has Docker mount the share as a temporary volume (created through the Docker API, so the password never appears in a process list; removed at the end of the run, and any left by a crash are removed at the next start), runs the official `restic/restic` image pinned by digest with the volumes mounted read-only, and reports back over HTTP, so a backup that takes an hour survives the tunnel dropping. Containers that use the volumes can be stopped for the copy and are started again whatever happens, before retention runs. A snapshot is read back before a run counts as a success and before retention removes anything, and retention refuses a rule that would remove every snapshot. Needs the `cifs` kernel module on the host and a first pull of the restic image.

## [0.8.0] - 2026-10-03

### Added
- **A health check.** The image has a `HEALTHCHECK` that runs `wharf-agent healthcheck`, so `docker ps` shows `(healthy)` or `(unhealthy)`. The agent listens on no port, so the check reads a small state file the running agent keeps up to date: healthy while the controller answers the agent's status check (every 10 seconds, within a minute) and, once the host is approved, while its state reaches the controller (at least every 45 seconds, within about two minutes, with 150 seconds of grace after the first connection). An agent waiting for approval is healthy.

## [0.7.0] - 2026-10-01

### Added
- A `stats_many` command: CPU, memory, network and disk of several containers in one call, for the controller's live stacks list. The figures come from the Docker engine's own API through the socket the agent already has, as exact byte counts (`docker stats` rounds them to three digits, which is useless to compute a rate over a few seconds). If that socket cannot be reached, for instance with a remote `DOCKER_HOST`, the agent falls back to `docker stats`, whose figures are rounded.

## [0.6.2] - 2026-09-30

### Security

- With `--controller-fingerprint` set, a connection where the controller presents no certificate is now refused instead of accepted. The TLS handshake already guaranteed a certificate, so this closes a path that could not be reached.

## [0.6.1] - 2026-09-30

### Security
- The image is built on Alpine 3.24.2 instead of 3.24.1, which brings OpenSSL 3.5.8 (CVE-2026-14456 in `libcrypto3` and `libssl3`) and expat 2.8.5 (CVE-2026-93990 in `libexpat`).

## [0.6.0] - 2026-09-30

### Added
- The state the agent reports now carries, for vulnerability scanning on the controller: each image's registry digest (`docker images --digests`; empty for an image built on the host), the id of the image each container runs (one grouped `docker inspect`, since `docker ps` does not expose it), and the host's CPU architecture. An older controller ignores the new fields.

## [0.5.0] - 2026-09-29

### Added
- Git stacks: if `secrets.refs.yaml` sits next to the compose file, the agent sends it (and `secrets.enc.yaml`, if any) to the controller and deploys with the environment it returns, instead of decrypting `secrets.enc.yaml` wholesale. Without that file nothing changes. In this mode both files must be regular files: a symlink is refused rather than followed out of the clone.

## [0.4.0] - 2026-09-21

### Added
- A `remove` tunnel command (`docker rm`), for the controller's new "Remove" action on a stopped container it didn't deploy itself.

## [0.3.0] - 2026-09-19

### Changed
- `docker logs --tail` is now controller-configurable per request (the controller's new full-page logs view can ask for anywhere from 100 lines to all of them) instead of a hardcoded 200.

## [0.2.0] - 2026-09-18

### Added
- The agent now reports its own version on every state push, so the controller can flag an outdated agent without the agent needing to know what "latest" means itself.

## [0.1.0] - 2026-09-16

Initial public release.
