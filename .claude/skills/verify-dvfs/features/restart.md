# Server restart

If the metaserver and the fileserver stop and start again, sessions keep working while only the metaserver is down, files are kept, and shares come back exactly as they were: granted ones remain and revoked ones do not return.

## Sub-features

- `outage` lets an open session keep using its fileserver.
- `hydrate` reloads users and shares from MongoDB.
- `files-kept` still lists files after the fileserver restarts.
- `reconnect` brings open sessions back without a `refresh`.
- `share-kept` still offers a granted folder.
- `share-revoked` does not bring back a revoked folder.

## How to get to it (user POV)

- Keep a client open while an operator restarts the servers, then sign in again.

## Driving it with dvfs_verify

Preconditions: nothing else is driving this cluster. `drive all` runs this one last, by itself.

Run `python $V drive restart`.

- **Set up.** `<alice>` shares `kept` and `revoked` with `<bob>`, then unshares `revoked`.
- **Outage.** The metaserver is stopped. `<alice>`'s `upload during.txt` still prints `uploaded successfully`.
- **Restart the metaserver.** The same binary starts on the same port. Its log prints `Recovered state:` with a non-zero `users=`.
- **Restart the fileserver.** `<alice>` and `<bob>` stay in `kept`. `[NOTIFY] Live updates are paused` appears, then `Live updates are back`. After that `<alice>`'s upload reaches `<bob>`. The fileserver registers again and republishes shares from its own permission files. The metaserver log prints `FS registered successfully`.
- **Proof.** `<alice>` signs in again and `ls` lists `during.txt`. `<bob>` signs in again. The menu lists `kept` and does not list `revoked`.

## Gotchas

- Restarting only the metaserver does not make the fileserver register again. A revoked share can come back only through the fileserver restart, so both are needed.
- The journey stops each process abruptly, after writes have finished. It does not test a crash during a write.
- A MongoDB outage is not driven.
