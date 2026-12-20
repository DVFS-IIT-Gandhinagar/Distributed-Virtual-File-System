# Live change notifications

When two users have the same shared folder open, a change by one prints a notice in the other's shell and drops the outdated cached copy.

## Sub-features

- `notify-new` announces a new file.
- `notify-update` announces a changed file.
- `cache-drop` makes the next `read` fetch the new content.

## How to get to it (user POV)

- Nothing to type. Stay in a shared folder while someone else uploads to it.

## Driving it with dvfs_verify

Preconditions: both users are in the same folder.

Run `python $V drive invalidation`.

- **Cache it.** `<bob>` runs `read v.txt`. `viscache` shows `v.txt (file (cached: true))`.
- **New file.** `<alice>` uploads `new.txt`. `[NOTIFY] New file uploaded` appears in `<bob>`'s shell, and `ls` lists it without a `refresh`.
- **Changed file.** `<alice>` uploads a new `v.txt`. `[NOTIFY] File updated` appears.
- **Folder changes.** `<alice>` runs `mkdir`, `trash` and `restore`. `<bob>` gets a notice for each, and `ls` follows.
- **Away and back.** `<bob>` runs `cd ..` from a subfolder after `<alice>` changed a file `<bob>` had cached. `read` gets the new version.
- **Idle.** `<bob>` does nothing for 50 seconds. The next change still reaches `<bob>`.
- **No open port.** `<bob>`'s client process listens on no TCP port except the sign-in one, 38485.
- **Proof.** `<bob>` runs `read v.txt` again and gets `version two`. No `[NOTIFY]` appears in the shell of `<alice>`, who made the changes.

## Gotchas

- A notice is sent only to users whose current folder is the one that changed. Someone in a parent folder or subfolder gets none.
- A notice can land just after the prompt is drawn, leaving the shell without a visible `dvfs>` until the next key. The shell still works.
- Notices come over a stream that the client opens. If the network dies silently, the client needs up to 35 seconds to notice. Until then it can still show old content. `TestWatch_NoticesSilentlyDeadConnection` covers this, the journey does not.
