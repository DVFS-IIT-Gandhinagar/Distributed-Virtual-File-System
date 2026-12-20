# Sign in and choose a root

A user signs in with their email and a Google token, sees a numbered menu of the roots they can open, and enters the shell in the one they pick.

## Sub-features

- `login` accepts a token issued for the typed email.
- `login-mismatch` refuses a token issued for a different email.
- `roots-menu` always offers the user's own `mydrive`.
- `roots-return` goes back to the menu from the top of a root.

## How to get to it (user POV)

- Start the client. It asks for the email, then the token, then the root.
- Type `cd ..` at the top of any root to return to the menu.

## Driving it with dvfs_verify

Preconditions: baseline only.

Run `python $V drive login-roots`.

- **Sign in.** Enter the email at `Enter your email:` and the token at `Paste your token:`. The `Available roots:` table lists `mydrive` owned by `you`.
- **Open a root.** Enter its number. `Type 'help' for available commands` and the `dvfs>` prompt appear, and `pwd` prints `mydrive`.
- **Return to the menu.** Type `cd ..`. The menu appears again.
- **Wrong token.** Give another email's token. The client exits with `token verification failed: ... does not match`.
- **Proof.** MongoDB `users` holds `<alice>` with `home_node_id: fs1`, and the fileserver has created a directory named after the user.

## Gotchas

- The token is a mock accepted only because `DVFS_AUTH_MOCK=true`. The browser sign-in is not exercised.
- `docs/client_cli.md` shows the menu as `[1] mydrive (personal)`. The real menu is a table with `#`, `ROOT` and `OWNER`.
