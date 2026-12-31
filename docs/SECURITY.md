# Security

## Threat model

**Defended**

- **Forgotten GPU on normal exits and cancellation**: `Guard.Run` registers deletion in a `defer` that uses its own context with a 2-minute timeout, so command failure, signal, timeout and spending-limit cancellation still attempt deletion, up to four times. A pod that could not be deleted is reported by id with exit code 4.
- **Crash recovery**: the journal records an `intent` entry with the pod's tag before `Create`; `Recover` lists pods and deletes only pods whose name equals an `intent` tag from the journal. A delete that returns `ErrNotFound` counts as deleted.
- **Foreign pods**: recovery never deletes a pod whose name is not an `intent` tag in the journal.
- **API key leakage**: `RunPod` reads the key only from `RUNPOD_API_KEY` and sends it as an `Authorization` header. Error messages do not include the key or response bodies. The key is not written to the journal or logs, and it is removed from the environment of the rented command.
- **Journal behind a symbolic link**: the journal is opened through `os.OpenRoot(filepath.Dir(path))` and `filepath.Base(path)`, so a journal file that is a symbolic link leading out of its directory is refused. The directory is not restricted: `--journal ../../x.jsonl` is accepted, because the path comes from the person who runs the tool.
- **False success**: `recover` fails when the journal does not exist, and the RunPod adapter does not follow redirects, so a redirected `DELETE` is an error and not a deletion.
- **Resource limits**: `--max-usd`, `--max-minutes` and `--max-hourly-usd` limit spend and time. None is set by default; without `--max-usd` or `--max-minutes`, `run` prints a warning and the pod runs until the command ends. A pod whose hourly price exceeds `--max-hourly-usd` is refused and deleted immediately. The pod that is deleted is always the one the creation answer named, and an empty pod id is an error, never a deletion. The journal is append-only and calls `Sync` after each entry.
- **Tags**: each pod name is `podguard-` plus 16 hexadecimal characters from `crypto/rand`.

**Not defended**

- A compromised environment can read `RUNPOD_API_KEY`.
- A malicious or faulty provider that ignores `Delete`, reports false prices, or changes pod names is not controlled; deletion depends on the provider API.
- The key travels in clear text if `--base-url` names an `http://` address; use one only for a local test server.
- `podguard` cannot clean up after `SIGKILL` or a power cut; run `podguard recover` afterwards.
- The journal is not encrypted or authenticated; anyone who can write the journal file can add or alter `intent` tags.
- If the process dies and `Recover` cannot reach the provider, the pod remains alive until deletion succeeds.
- A spending limit covers only the hourly price reported at creation, not storage or network costs.
- The tool does not isolate the command, protect data on the pod, or enforce limits after the provider's reported hourly price changes.
- Tests never rent a real pod and use no network beyond `127.0.0.1`.

## Secrets

No secrets are stored or logged. The RunPod API key is read only from `RUNPOD_API_KEY`. Tests use the simulated provider and local HTTP recordings on `127.0.0.1` only.
