# 0209 - Worker folders are generic

Date: 2026-12-12
Status: The owner decided the goal on 2026-12-12: agent-net is a generic software factory and holds no knowledge of any language, build tool or engine. The design below is a worker's, for the lead to accept.

## Context

A sandboxed worker writes only in the folders it is given, so a tool that keeps its cache in the home folder fails. agent-net answered tool by tool: `GOCACHE`, `GOTMPDIR`, `UV_CACHE_DIR`, `npm_config_cache`, `PIP_CACHE_DIR`, `CARGO_HOME`, a Go module cache found with `go env`, a shared Go build cache with its own trim, and a `uv cache prune` setting. Every new language would add more.

## Decision

- **Two folders, named as the OS names them.** `XDG_CACHE_HOME` is one cache home that all workers of a machine share (`worker-cache` in the daemon state folder). `TMPDIR` is a temp folder, in RAM on Linux when there is room. Every harness sandbox lets a worker write both.
- **macOS also gets `~/Library/Caches`.** Some tools ignore `XDG_CACHE_HOME` there. Go is one: it asks the OS for the user cache folder, and only `HOME` moves that.
- **What a tool wants by its own name is the owner's to say.** The `workers.env` setting adds `NAME=value` variables to every worker. It is how a tool with a folder of its own in the home folder (`~/.cargo`, `~/.npm`, a module cache) is pointed below the cache home.
- **A Codex worker on macOS keeps the system temp folder.** Codex opens only the folder `TMPDIR` names, and some macOS tools use the system one whatever `TMPDIR` says.
- **The Codex merger writes the user cache folder.** Its thread runs on the owner's app server, whose environment the daemon does not set.
- **Cleanup knows no tool.** A folder of the cache home goes as a whole: when nothing was written in it for `workers.cache_max_age`, or, over `workers.cache_max_bytes`, the one written longest ago first. One written in the last 70 minutes stays. Temp entries go by age.

## Why one shared cache home

A cache per worker starts cold for every new worker: each one compiles and downloads everything again. The tools that use `XDG_CACHE_HOME` are made for several processes at once. The cost is that one worker can change what a later one builds with; both run in the same fence.

## Costs

- A Mac worker can write the owner's own program caches, among them build caches that the owner's unsandboxed builds trust. That is a way out of the fence. Before this change a worker could write only agent-net's own caches.
- Without `workers.env`, a sandboxed worker cannot download a new Rust crate, npm package or Go module, because those folders are in the home folder.
- The daemon no longer trims inside a cache, so a busy machine can stay above the size cap until a quiet hour.
- The daemon no longer trims `~/.cache/go-build` or runs `uv cache prune`. Both tools trim or can be cleaned by their owner.
- An Antigravity worker of a project with the OS wrapper turned off no longer gets the Go folders added for agy's terminal sandbox. This replaces [0051](0051-agy-worker-toolchains.md).

## Gone

`GOCACHE`, `GOTMPDIR`, `UV_CACHE_DIR`, `npm_config_cache`, `PIP_CACHE_DIR`, `CARGO_HOME`, `UV_NATIVE_TLS` and `PIP_CERT` are no longer set (`SSL_CERT_FILE` stays). `~/.cargo/bin`, `~/.bun/bin` and `~/go/bin` are no longer added to `PATH` (`~/.local/bin` stays). The `cleanup.uv_prune` setting is removed. `AGENT_NET_GOCACHE` and `AGENT_NET_GOTMPDIR` are now `AGENT_NET_WORKER_CACHE` and `AGENT_NET_WORKER_TMPDIR`. The `workers.cache_*` and `workers.tmp_max_age` settings keep their names and now mean the generic folders.

This changes the list of writable folders in [0197](0197-worker-write-fence.md). Its rule stays.
