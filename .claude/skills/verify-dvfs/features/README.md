# DVFS verification map

The maintained source for verifying what DVFS users see. Read this index, then use the matching feature file as the recipe. `V` is `.claude/skills/verify-dvfs/scripts/dvfs_verify.py`.

## Baseline preconditions

- `python $V up` printed `READY` and `python $V doctor` exits 0.
- Never drive an instance this run did not start.
- The cluster starts with no users and one fileserver, `fs1`. A user exists after their first sign-in.

## Driving conventions

- `python $V drive <feature>` runs the whole recipe. The bullets in each file say what it types and what must appear.
- Drives use new users such as `alice.files-143015@example.com`, shown as `<alice>`.
- File names cannot contain spaces: the shell splits commands on whitespace.

## Proof and skip reporting

- Cite the evidence folder printed next to `PASS` or `FAIL`.
- Report a `FAIL` as it is. Never loosen a check to make it pass. If the cause is missing seed data, say so in that feature's `Gotchas`.
- A feature is verified only for the entry points its journey drives. Report the others as not driven.

## Feature entry contract

Each file has an H1, one paragraph, then four H2s in this order: `Sub-features`, `How to get to it (user POV)`, `Driving it with dvfs_verify`, `Gotchas`.

## Features

- [Sign in and choose a root](./login-roots.md)
- [Work with files and folders](./files.md)
- [Share a folder](./sharing.md)
- [Trash and restore](./trash.md)
- [Live change notifications](./invalidation.md)
- [Server restart](./restart.md)

## Unmapped

- Admin console (`cmd/admin`, HTTP and a React UI whose build output is not in git).
- Setting storage quotas from the admin console. `drive quota` writes the config file instead.
- Direct fileserver connection (`client -meta=false`) and Gist discovery (`-use_gist`).
- Uploading or downloading whole folders, and `delete -r` / `delete -t`.
