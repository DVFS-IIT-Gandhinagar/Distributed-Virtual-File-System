# Live change notifications

When two users have the same shared folder open, a change by one prints a notice in the other's shell and drops the outdated cached copy.

## Sub-features

- `notify-new` announces a new file.
- `notify-update` announces a changed file.
- `cache-drop` makes the next `read` fetch the new content.

## How to get to it (user POV)

- Nothing to type. Stay in a shared folder while someone else uploads to it.

## Driving it with dvfs_verify

Preconditions: both users are in the same folder, and the one being notified was active in the last 45 seconds.

Run `python $V drive invalidation`.

- **Cache it.** `<bob>` runs `read v.txt`. `viscache` shows `v.txt (file (cached: true))`.
- **New file.** `<alice>` uploads `new.txt`. `[NOTIFY] New file uploaded` appears in `<bob>`'s shell, and after `refresh`, `ls` lists it.
- **Changed file.** `<alice>` uploads a new `v.txt`. `[NOTIFY] File updated` appears.
- **Proof.** `<bob>` runs `read v.txt` again and gets `version two`. No `[NOTIFY]` appears in the shell of `<alice>`, who made the changes.

## Gotchas

- A notice is sent only to users whose current folder is the one that changed. Someone in a parent folder or subfolder gets none.
- A notice can land just after the prompt is drawn, leaving the shell without a visible `dvfs>` until the next key. The shell still works.
- A user idle for more than 45 seconds gets none.
- `mkdir`, `trash` and `restore` send no notice on `main`. Pull request 21 added that and was reverted in `089d86a`.
