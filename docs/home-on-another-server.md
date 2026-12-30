# Lands of a repository with its home on another server

motte can give a repository of one server a home on another one (`motte repo move`, see the operations guide of motte). The refs live at the home from then on. This guide sets up the two wards, so that `ward land` works as before for a person who knows only the ward here. The contract is in `docs/architecture.md`, sections "Home on another server" and "Keys of other servers".

"Here" is the server that people use. "The home" is the other one. A land goes from the person to the ward here, and from there to the ward at the home. The ward at the home runs the checks and lands. The ward here keeps no rule about these lands.

## What the home needs

- A ward of its own beside its motte, with its own state and its own `WARD_MOTTE_KEY_FILE`.
- A runner for the repository in its `WARD_RUNNERS`. The runner reads the tree from the motte of the home. Use a runner of its own, so that a fault at one server does not stop the checks of both.
- `WARD_LAND_REFS`, `WARD_REQUIRED_CHECKS` and `WARD_WAIVED_CHECKS` as you want them for the repository. The values here do not count for it any more. A waiver at the home is set at the home.
- `WARD_AUDIENCE`: its public URL. The value must equal the `url` of step 3 below byte for byte.

The key of the ward here (`WARD_MOTTE_KID`) reads the home of a repository at the motte here. The scope `read` is enough when that motte takes it on `GET /v1/repos/{path}`. An older motte needs the scope `operator` for it.

## Set up

1. Here, make a key: `ward keygen --public east.pub > east.pem`. Keep `east.pem` as a secret of the ward here. The public key is no secret.
2. At the home, with an operator token, register it. The principal is the name that you give the server here. The command prints the `kid`.

   ```bash
   WARD_URL=https://east.example ward key add --class server --principal west --public-key east.pub --repo native:PATH
   ```

3. Here, set `WARD_HOMES` and start ward again. The name of the entry is the name of the home in `MOTTE_HOMES` of the motte here.

   ```bash
   WARD_HOMES='{"east":{"url":"https://east.example","kid":"sk_...","key_file":"/run/ward/east.pem"}}'
   ```

   In the Helm chart, the values are `audience` at the home and `homes` here.

ward here now asks its motte for the home of the repository at each land. While motte does not answer, no land starts, also of a repository that lives here: `ward land` reports `home_unknown` and uses a one-minute window to decide whether to ask again. Each POST can take up to 75 seconds, so the last answer can arrive after the minute ends. Nothing else changes for the repositories that live here.

You can do these steps before the move. Until the move, the lands of the repository land here.

## Move the repository

1. Wait until no land of the repository is open here: `GET /v1/lands?repo=native:PATH&state=STATE` answers an empty list for each of the states `queued`, `checking` and `landing`. Without `state`, the answer holds only the newest 100 lands, and an old open one can be missing. A land that is open during the move fails with `home_elsewhere`. It changed no ref. Run `ward land` again after the move.
2. Take the repository out of the mirrors of this ward, because it sees no event of the repository after the move. Then move the repository, as the operations guide of motte says. Go on only when `motte repo state` says that the move has ended.
3. Land a small change with `ward land`. The runner of the home must run its checks. `ward audit --repo native:PATH` shows `passed` here, and `landed` at the home with the person as the principal and the `sk_` kid as the device.
4. When there is a mirror, put the repository into the mirrors of the ward at the home, push a test branch, and look for it at the other git host.

## Take the repository back

1. Check that `WARD_LAND_REFS`, `WARD_REQUIRED_CHECKS` and the runner here still have the repository. They count again from the return on.
2. Wait until no land of the repository is open at the home: read the list of step 1 above there.
3. Take the repository out of the mirrors of the ward at the home. That ward sees no event of the repository after the return.
4. Take the repository back, as the operations guide of motte says, and go on only when `motte repo move --back` printed `opened`.
5. Land a small change with `ward land`. `ward audit` shows `landed` here. `WARD_HOMES` can stay as it is.
6. When there is a mirror, put the repository back into the mirrors of this ward, push a test branch, and look for it at the other git host.

## What people see

The commands stay the same, and so do the results of a check, a conflict and a land. A person needs no credential at the home. These errors are new:

| Code | Meaning | What to do |
|---|---|---|
| `home_unknown` | motte here did not say where the home is or refused to say it. No land started. | Look at motte here, and run `ward land` again. When the message says that motte refused, it also says why. For a missing scope, update motte here, or give the key of ward the scope `operator`. |
| `home_elsewhere` | `WARD_HOMES` has no entry for the home, or the land was open here during a move. No land started at the home. | Add the entry, or run `ward land` again after the move. |
| `home_unavailable` | The home gave no answer. The message has the ID of the land, which may go on there. | Read `GET /v1/lands/ID` here until it answers. A 404 here does not tell you whether the change landed. This server can delete its forwarding record 30 days after the first request or lose access to the home when you remove its configuration. Check the ref and `ward audit --repo native:PATH` at the home. Retry only if you confirm that the change did not land and no land is in progress. |
| `home_refused` | The home does not accept the key of the ward here for this repository. | At the home, look at `ward key list`: the key must be active and list the repository, and `WARD_AUDIENCE` must be the `url` of `WARD_HOMES`. The clocks of the two servers must agree within 30 seconds. |

`ref_not_allowed`, `land_invalid`, `check_failed` and the others come from the home, so change its configuration and not the one here.

A person can stop `ward land` at any time. As for any land, that stops only the command, and the land goes on. `GET /v1/lands` and the lists of checks here do not show the lands of the home.

## Change the repositories or the key

- Another repository with the same home: `ward key repos --repo native:A --repo native:B KID` at the home. The list replaces the old one, so give all repositories.
- A new key: make it, register it at the home beside the old one, change `kid` and `key_file` here, start ward, land once, and then revoke the old one at the home. ward at the home reads and repeats only the lands of the key that started them, so change the key when no land is open.
- A key that somebody else can have: revoke it at the home at once. It can start lands of the listed repositories in the name of any person, under the rules of the home. It cannot change a setting, a check or a key.

## Turn it off

Take the repositories back first. Then remove `WARD_HOMES` here and revoke the key at the home. ward here then answers 404 for the lands that it passed on. The audit rows stay.

An earlier release of ward refuses the state file of this one. ward keeps a copy of the state file from before the migration beside it (see Going back to an earlier state file in `docs/architecture.md`).
