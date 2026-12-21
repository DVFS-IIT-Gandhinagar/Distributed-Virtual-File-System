---
name: verify-dvfs
description: Launch a disposable DVFS cluster (MongoDB, metaserver, fileserver) and drive the real client shell (the `dvfs>` REPL) the way a user does, capturing transcripts and database and disk evidence. Use to prove a change to the client, fileserver, metaserver, sharing, trash, caching or storage code works in the running app, or to reproduce a user-visible bug.
---

# Verify DVFS

The primary surface is the interactive client (`cmd/client`): an email and token prompt, a numbered root menu, then the `dvfs>` shell. `scripts/dvfs_verify.py` starts a private cluster and types into the real client binary through a pseudo-terminal.

Run every command from the repository root. Below, `V` is `.claude/skills/verify-dvfs/scripts/dvfs_verify.py`. Use `python3` where `python` does not exist.

Needs: Go (version in `go.mod`), a running Docker daemon, Python 3.9+. On Windows also `pip install pywinpty`.

## Launch

```bash
python $V up
```

Ready when it prints `READY in Ns: metaserver :P, fileserver :P, metrics :P`. That line means MongoDB answered a query and `fs1` is registered as healthy, not only that ports are open. The first run compiles everything and generates a CA; later runs take a few seconds.

What it does:

- Copies the working tree's Go sources, uncommitted changes included, to `~/.cache/dvfs-verify/src` and builds there with `-tags use_google_auth`, as `make build` does.
- Starts its own `mongo:7` container on a random loopback port, with an empty database.
- Starts the metaserver and a fileserver named `fs1` on free ports, with TLS on and `DVFS_AUTH_MOCK=true`.

**Never run `make certs` in the repository to get this working.** When `certs/ca.*` is absent it generates a new CA and overwrites the production Root CA embedded in `internal/client/ca.go`.

After editing Go code, run `down` then `up`. A running cluster keeps its old binaries.

## Doctor

```bash
python $V doctor
```

Read-only. Exit 0 means worth driving. It checks that both server processes are the ones this run started and own their ports, that the running build matches the current working tree, that metrics answer, that `fs1` is healthy in MongoDB, and that free disk is above the fileserver's 20 GiB reserve. Run it first whenever anything looks off.

## Drive

Mapped features (recipes in [`features/`](features/README.md)):

```bash
python $V drive sharing     # login-roots | files | reupload | empty-upload | name-taken | sharing | trash | invalidation | quota | restart
python $V drive all         # under a minute; independent features run in parallel
```

Exit 0 only if every check passed. Each drive creates new users, so it can be repeated on one cluster.

Anything else, one user at a time:

```bash
python $V repl --user alice --put ./local.txt "mkdir docs" "cd docs" "upload local.txt" ls
python $V repl --user bob --root docs:alice@example.com ls
```

`--user alice` signs in as `alice@example.com`. `--put` copies a file into the client's working directory. State persists between `repl` calls until `down`. `repl` prints what the app said and does not judge it: read the output for `Error:`.

For two users interacting live, add a journey: write a `j_*` function in the script, register it in `JOURNEYS`, and add its feature file. `client.run(cmd, regex)` waits for the prompt and fails if the output does not match. `client.expect(regex)` waits for text that arrives unprompted, such as `[NOTIFY]`.

Stable handles: `Enter your email:`, `Paste your token:`, `Select root [1-N] or 0 to exit:`, the `dvfs>` prompt, and the messages printed in `internal/client/cobrahandler.go`.

## Evidence

Written to `~/.cache/dvfs-verify/evidence/<run-id>/<journey>-<time>/`:

- `<user>-*.transcript.txt`: the whole terminal session, commands and output.
- `result.json`: each check, what was observed, and the build hash.
- `mongo.json`: users, shares and fileservers after the journey.
- `error.txt`: traceback, only if the journey broke.

`down` adds `metaserver.log` and `fileserver.log` to the run's folder.

Proof standards:

- Go through the client shell. Calling gRPC, editing MongoDB or using `internal/` packages is not a user path.
- Show the action and the state it caused. A success message alone is not proof.
- Check the side effect too: bytes under the fileserver's data directory, or the MongoDB record.
- `ls` and `read` are answered from the client's cache. To prove server state, use a new session, `refresh`, or `download`.
- Google sign-in is the only thing mocked. Token parsing, the email match, sessions and TLS are real. Do not claim the real Google flow was verified.

## Cleanup

```bash
python $V down
```

Run it after every attempt, including failed ones. It stops only processes whose pid still runs this run's executable, removes only the container it created, and deletes the run's data. Evidence stays. Never stop DVFS processes or MongoDB containers by name: the user may have their own.

## Isolation

Runs do not share ports, databases, data or client home directories, so two clusters can run side by side. With more than one, pass `--run <id>` to `doctor`, `drive`, `repl` and `down`.

One shared resource remains: every client tries to bind OAuth callback port 38485. Later clients log `[AUTH NOTICE] Could not bind callback listener` and carry on.

## Not verified

Driven end to end on Windows 11 and on Ubuntu 24.04 under WSL 2, both with Docker Desktop. **macOS has never been run.** It uses the same terminal code as Linux, but finds processes with `ps` instead of `/proc`, and the client reads the token differently there (`cmd/client/tokeninput_darwin.go`). Also not covered: several fileservers, real network addresses, the production CA, systemd units, and the surfaces listed as unmapped in the feature index.
