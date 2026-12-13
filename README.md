# filharmony-nisealer

> **Experimental.** Built for a private test network. Not audited. It can lose funds and sectors, and nothing about its interfaces is stable. Do not use it on mainnet.

A standalone sealer for non-interactive PoRep (NI-PoRep) sectors of the filharmony miner assembly (see `../common/README.md`), and the tool that commits what it sealed.

An NI-PoRep sector needs no pre-commit and no wait for a seed: it is sealed in one go and activated by a single `ProveCommitSectorsNI` message, which also names the Window PoSt deadline the sector goes into. That splits the work cleanly in two:

```
filharmony-nisealer (daemon, any host)        on the miner's host
  ni_sector_create                              copy sealed + cache by hand into
    ap -> pc1 -> pc2 -> c1 -> c2 -> finalize      <sectors dir>/<n>/
  sectors/<n>/sealed, cache/, commit.json  -->  filharmony-nicommit commit.json -open-at 09:30
                                                  -> ProveCommitSectorsNI
                                                wdpost and winpost prove the sector from then on
```

The sealer never sends a chain message and needs no other daemon. `sealer`, `wdpost` and `winpost` are untouched: they find the copied sector by its path, like any other.

## The sealer

`ni_sector_create` reserves a sector number, fixes the seal ticket and runs the `fm-*` jobs one after the other by itself. A step that fails stops the sector with `last_error`; `ni_sector_resume` takes it on from there, also after a restart. A sector that reaches `ready` has in `sectors/<n>/`:

- `sealed` and `cache/` (finalized: `p_aux`, `t_aux`, tree-r-last), what PoSt needs;
- `commit.json`, the bundle: miner, sector number, seal proof, CommR and sealed CID, ticket and its epoch, the aggregate proof, and the epoch by which the sector must be committed.

What ties a sealed sector to the chain:

- **The miner and the sector number** are part of the replica. The miner actor accepts a sector only from its own miner id and under the number it was sealed with, so `[miner] actor` and the number can't be changed afterwards. Give this sealer a range (`sector_numbers`) no other sealer of the miner uses.
- **The ticket** is the miner's seal randomness at some epoch. With `[node]` set it is drawn one finality behind the head; without, pass `ticket` and `ticket_epoch` to `ni_sector_create` (with a node, a ticket passed in is checked against it). The chain takes the commit for 180 days after the ticket's epoch.
- **No seed.** The proof's challenges come from the replica itself. `fm-c2` returns the SnarkPack aggregate of the sector's partition proofs, verified, which needs `v28-fil-inner-product-v1.srs` in the params dir.

`[node]` is optional and only read (a read token is enough): it draws tickets and tells which sector numbers the chain has allocated.

## Handing a sector over

1. Copy `sectors/<n>/sealed` and `sectors/<n>/cache` into `<sectors dir>/<n>/` on the miner's host, a directory both wdpost and winpost search (their `sectors_dirs`).
2. Run `filharmony-nicommit` there on the sector's `commit.json`.
3. Once the commit is on chain, `ni_sector_remove` frees the sealer's copy. With `[node]` set, `ni_sector_list` and `ni_sector_status` look a ready or removed sector up on chain (`on_chain`) and say when it was committed (or when its number holds another replica), so `next` stops asking for the hand-over and a removed one reads "handed over"; best wait for the sector's first Window PoSt before removing the copy.

**Files first, then the commit.** From the moment the sector is on chain, wdpost proves it at its deadline, and a sector it can't find faults.

## The commit tool

```sh
bin/filharmony-nicommit -config run/nicommit.toml -open-at 09:30 path/to/commit.json
bin/filharmony-nicommit -config run/nicommit.toml -deadline 32 -yes path/to/commit.json
```

It refuses, before anything is sent, unless:

- the bundle is for this miner and network, its number is free on chain, no commit of it waits in the node's message pool, and its ticket is still good (reckoned from the ticket's epoch, not from what the bundle says);
- wdpost is reachable, running, enabled and proving this miner;
- the sealed file and cache are in one of the directories wdpost searches, complete, and `fm-check` can prove them with the bundle's CommR;
- the deadline does not open within 70 epochs: a deadline takes new sectors until one challenge window (60 epochs) before it opens, and the message needs time to land;
- the initial pledge is within `max_pledge_fil`.

**Where the files are checked.** The tool asks wdpost for its sectors dirs (`sectors_dirs` in the detail of its `/v1/status`) and looks there, since that is where the sector will be proven from; it must run on wdpost's host for those paths to mean the same. Its own `[storage] sectors_dirs` are compared with them, and a difference is printed as a warning. If wdpost's status lists none (an older wdpost), the tool falls back to its own `sectors_dirs` and says so loudly, on stderr and in the outcome's `warnings`: then nothing checks that the two agree. winpost's dirs can't be asked for and are not checked.

The deadline is `-deadline N`, or `-open-at HH:MM` (the deadline that is open at that local time of day), or `proving_deadline` from the config. It then shows the sector, its files, deadline, expiration and pledge, asks (unless `-yes`), and sends the message from the worker with the pledge as its value. After a yes it looks again at what time changes — the head, the sector on chain, the deadline's margin, wdpost, the files' place — and sends nothing if any of it no longer holds.

The message's CID is recorded in `state_dir` before it is waited for. A second run on the same bundle waits for that message instead of sending another; only one the node lost, or that failed on chain, is sent again. A sector already on chain is reported as such. If the record can't be written after the push, the outcome is printed with the message's CID and the run ends with an error; the next run finds the message in the node's pool, or the sector on chain, and sends nothing. The outcome is printed as JSON on stdout (`state`: `committed`, `already_active`, `pending`, `dropped`, `failed`, `declined`); the exit status is 0 only for the first two.

## Requirements

- Linux, Go 1.27.3 or later.
- The `common` repo checked out next to this one: `go.mod` has `replace github.com/dire-states/filharmony-common => ../common`. The layout the example configs and the tests assume is

  ```
  <root>/filharmony/common, nisealer, wdpost, ...   the repos
  <root>/filharmony/run/tokens, params, parents     shared, not in any repo
  <root>/filosophy                                  the fm-* binaries
  ```

- The fm-* binaries built in `<root>/filosophy` (`make`), and the proof parameters with the SnarkPack SRS (`make params` there; link or copy them to `<root>/filharmony/run/params`, or point `params_dir` at them).
- For the sealer: nothing else, or a Lotus node token with read rights to draw tickets. For `filharmony-nicommit`: a Lotus node token with sign rights (`lotus auth create-token --perm sign`), the worker key in the node's wallet, and wdpost's control token.
- A control token of the sealer's own, which `fhctl` presents:

  ```sh
  mkdir -p ../run/tokens
  openssl rand -hex 32 > ../run/tokens/nisealer
  chmod 600 ../run/tokens/*
  ```

  A token file that its group or others can read is refused.

`[tasks] env` in the config adds variables to the environment of the fm-* tasks, over the daemon's own: the place for the proofs library's settings, which `../filosophy/README.md` lists: the GPU ones, and `FIL_PROOFS_USE_MULTICORE_SDR=1`, without which PC1 runs single-threaded (on 32 GiB about 3 hours instead of 7-9). The status shows their names. For GPU proving the fm-* binaries must be built with `make FEATURES=cuda`; a GPU build that can't use the card carries on with the CPU: the proof is good but slow, and the job record then has `gpu_fallback` with the library's warning (`job_status`, `job_list`).

## Run

```sh
make                                              # bin/filharmony-nisealer, bin/filharmony-nicommit
mkdir -p run
cp conf/nisealer.example.toml run/nisealer.toml   # then fill in the miner
cp conf/nicommit.example.toml run/nicommit.toml
cp conf/nisealer-ctl.example.toml run/nisealer-ctl.toml
bin/filharmony-nisealer -config run/nisealer.toml

../common/bin/fhctl -config run/nisealer-ctl.toml ni_sector_create
../common/bin/fhctl -config run/nisealer-ctl.toml ni_sector_list

make test                                         # go vet, go test -race; the lifecycle test seals a 2 KiB sector with the real binaries, or skips without them
```

Relative paths in a config resolve against the config file's directory. `deploy/` has a systemd user unit; its paths assume the checkout is in `~/filharmony/nisealer`. Stopping the daemon stops its jobs: the step ends as interrupted and the sector is resumed after the restart. Restart it only when no job runs (`ni_job_list`).

The sealer speaks control protocol v1 on `[control] listen` (default 127.0.0.1:8712). It is driven with `fhctl` and a config that lists it as the only sealer. `mcp` and `web` show it when it is listed as an `[[assembly.sealer]]` in their config: its list and status tools also answer under the plain sealer names (`sector_list`, `sector_status`, `job_*`).

## Tools

| Tool | Kind | |
|---|---|---|
| `ni_sector_create` | local | reserve a number, fix the ticket, seal; optional `sector_number`, `ticket` + `ticket_epoch` |
| `ni_sector_resume` | local | go on after a failed or interrupted step |
| `ni_sector_status`, `ni_sector_list` | read | state, job, last error, files, `commit_before_epoch`, next step |
| `ni_sector_remove` | local, destructive | delete a sector's files here; its number is not sealed again |
| `ni_job_list`, `ni_job_status`, `ni_job_wait` | read | the `fm-*` jobs |
| `ni_job_cancel` | local, destructive | stop a running job |

`/v1/status` detail: `actor`, `network`, `sector_numbers`, `seal_proof`, `sectors_dir`, `sectors`, `busy`, `jobs_running`, `node_configured`, `task_binaries_present`, `proof_params_present`, `states`.

## Not done

Several sectors in one aggregate and one message (the chain takes up to 65), Snap Deals on NI sectors, and committing from the `mcp`/`web` front ends.
