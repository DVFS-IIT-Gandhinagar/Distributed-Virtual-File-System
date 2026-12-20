# Share a folder

An owner shares a folder with another user, who then sees it as an extra root and can read its files until the owner revokes it.

## Sub-features

- `share` grants access to the current folder.
- `shared-root` shows the folder in the other user's root menu.
- `shared-read` lets them read the owner's files.
- `unshare` revokes access, including for a session already open.

## How to get to it (user POV)

- Owner: `cd` into the folder, then `sharewith <email>` or `unsharewith <email>`.
- Other user: the root menu, at sign-in or after `cd ..` from the top of a root.

## Driving it with dvfs_verify

Preconditions: the other user has signed in at least once. The journey signs `<bob>` in first.

Run `python $V drive sharing`.

- **Share.** In `proj`, `<alice>` types `sharewith <bob>`. It prints `Root directory shared successfully`.
- **See it.** `<bob>` returns to the menu. A root named `proj`, owned by `<alice>`, is listed.
- **Read it.** `<bob>` opens it, and `read plan.txt` prints the owner's text.
- **Revoke.** `<alice>` types `unsharewith <bob>`. In the session `<bob>` still has open, `download plan.txt` prints `Error:`, and the root is gone from the menu.
- **Proof.** MongoDB `shares` gains one document for `<bob>` after sharing and has none after revoking.

## Gotchas

- `sharewith` applies to the current folder, although the message says "Root directory".
- After revoking, `read` can still print a file the other user had already cached. Use `download` to test access.
- Sharing twice prints `The given already has the access to this directory`.
