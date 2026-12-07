# Smoke test

One command that sets up and load-tests a running Bifrost end to end. All you need is a Bifrost instance; the smoke test brings its own mock providers.

It runs these steps:

1. Checks that Bifrost is reachable and that its management API accepts your API key, if you gave one.
2. Builds the [mocker](../mocker/README.md) and starts one mocker per provider on this machine.
3. Registers each mocker in Bifrost as a custom OpenAI-compatible provider (`smoke-mock-1`, `smoke-mock-2`, …) with the number of keys you asked for.
4. Sends one request per provider through Bifrost and waits until each one answers. If Bifrost requires a virtual key and you didn't pass one, it creates a temporary key that covers only the smoke providers.
5. Sends constant-rate load, split evenly across the providers, then prints latency and success per provider.
6. Reads Bifrost's own timing of the same requests from its request logs, prints its overhead per provider and writes a JSON report.
7. Removes the providers and the temporary virtual key, then stops the mockers. Ctrl-C also cleans up.

Exit code: `0` pass, `1` fail, `2` bad flags or config, `130` interrupted.

## Quick start

Run it on the machine where Bifrost runs, from the repository root:

```bash
go run ./smoke-test -bifrost-url http://localhost:8080
```

With an API key, more load, 4 providers and 3 keys each:

```bash
BIFROST_API_KEY=your-key go run ./smoke-test -bifrost-url http://localhost:8080 \
  -rate 500 -duration 60 -providers 4 -keys 3
```

With a different latency per provider and per key:

```bash
go run ./smoke-test -bifrost-url http://localhost:8080 \
  -providers 3 -provider-latencies 20,100:20,500 \
  -keys 4 -key-latencies 50,200
```

With every setting in a file (see [`example.json`](example.json)):

```bash
go run ./smoke-test -config smoke-test/example.json -bifrost-url http://localhost:8080
```

Sample output:

```
==> Results
      provider  mocker ms  requests  success  rate/s   ok/s      mean       p50       p90       p99       max
  smoke-mock-1          0       500  100.00%    50.1   50.1    2.55ms    2.41ms    3.59ms    9.41ms   28.53ms
  smoke-mock-2         20       500  100.00%    50.1   50.0   23.01ms   22.71ms   23.98ms   32.17ms   56.86ms
  smoke-mock-3     100:20       500  100.00%    50.1   49.6  102.37ms  101.68ms  119.16ms  123.04ms  132.01ms
           all                 1500  100.00%   150.3  148.8   42.64ms   22.71ms  111.22ms  122.09ms  132.01ms
    latency as the load generator sees it, including the network to Bifrost

==> Measured by Bifrost (from its request logs)
      provider  logged  overhead p50      p90      p99       max  upstream p50  total p50
  smoke-mock-1     500       1.147ms  1.824ms  2.936ms   8.635ms       0.362ms    1.556ms
  smoke-mock-2     500       1.194ms  1.836ms  3.953ms  13.717ms      20.630ms   21.893ms
  smoke-mock-3     500       1.332ms  1.923ms  2.917ms   8.771ms      99.141ms  100.575ms
           all    1500       1.220ms  1.863ms  3.793ms  13.717ms      20.630ms   21.893ms
    overhead: Bifrost's own time, total minus the time spent waiting on the mocker (upstream);
    it leaves out the network to the load generator and to the mocker

PASS: every provider succeeded on at least 99.00% of requests
```

## Reading the results

The two tables measure the same requests from two sides.

**Results** is what the load generator sees: from sending a request to reading the whole response, failed requests included. It counts everything between the client and the mocker, including the network to Bifrost. Percentiles come from Vegeta's streaming estimator.

**Measured by Bifrost** comes from Bifrost's request logs (`GET /api/logs`), which record three timings per request:

| Column | Meaning |
| --- | --- |
| total | Bifrost's own wall-clock time for the request |
| upstream | time Bifrost spent waiting on the provider, summed over every attempt; this covers the network to the mocker and the mocker's latency |
| overhead | total minus upstream: Bifrost's own processing |

These percentiles are exact, computed from every logged request. The load requests carry the User-Agent `bifrost-smoke-test/<prefix>-<run id>`, so the test reads back only this run's requests, and you can filter for them in Bifrost's logs view. The verification requests in step 4 use `bifrost-smoke-test/verify` and are left out.

Compare the two tables. If the client's tail is much slower than Bifrost's total, the time went somewhere Bifrost's clock does not see: the network, connection setup, requests queued before Bifrost's handler starts, or a load generator short of CPU. Bifrost's overhead alone would hide that, so look at both.

Notes:

- Bifrost's overhead includes the cost of writing the request log itself.
- When Bifrost retries a request, the wait between attempts counts as overhead. The test reports how many requests were retried. Measure overhead with `-max-retries 0`, which is the default.
- Bifrost writes logs asynchronously. The test waits until every request is logged, or the count stops growing, for up to 2 minutes.
- Bifrost's timings need Bifrost v2.0.0 or later with logging on, which is the default. Without them the test still runs and passes or fails on the client's results. Skip the logs with `-no-bifrost-logs`.

## Requirements

- Go 1.24+ on the machine that runs the test, to build the mocker. To skip the build, pass a prebuilt binary with `-mocker-bin`.
- A Bifrost release that supports custom providers. The test stops with a clear message on builds that don't.
- A network path from Bifrost to the mockers (see below).
- For Bifrost's own timings: Bifrost v2.0.0 or later with logging on (the default). They are optional.

## Where the mockers run

The mockers run on the machine that runs the smoke test, and Bifrost has to reach them:

- **Same host, Bifrost runs natively or with `--network host`:** the defaults work. The mockers listen on `127.0.0.1`.
- **Bifrost in Docker on the same host:** bind the mockers to all interfaces and give Bifrost the address of the Docker bridge, for example `-mocker-bind 0.0.0.0 -mocker-host 172.17.0.1`.
- **Smoke test on another machine:** `-mocker-bind 0.0.0.0 -mocker-host <this machine's IP, as Bifrost sees it>`, and open ports `-mocker-port` through `-mocker-port + providers - 1`.

If `-mocker-host` is not a loopback address, the providers are registered with `allow_private_network`, so Bifrost accepts private IPs.

When the load generator runs on the Bifrost host, both compete for CPU. At high rates, run the smoke test from a second machine.

## Authentication

- `-api-key` (or `BIFROST_API_KEY`) goes on management and inference requests as `Authorization: Bearer <key>`. A value that already names a scheme, such as `Basic …`, is sent unchanged. Use `-api-key-header` to send the key in a different header, as a bare value. Use `-no-inference-auth` to send it on management calls only.
- `-virtual-key` (or `BIFROST_VIRTUAL_KEY`) goes on inference requests as `x-bf-vk`. The key must allow the `smoke-mock-*` providers. If you don't pass one and Bifrost requires one, the test creates a temporary virtual key and deletes it at the end.

API keys and virtual keys are read only from flags or the environment, never from the config file.

## Mocker settings

Latency and failure settings use the mocker's own syntax:

| Setting | Form | Meaning |
| --- | --- | --- |
| latency | `100` | fixed 100 ms |
| | `100:20` | 100 ms ± 20 ms jitter |
| | `50:120:200:600` | sampled so that p50/p90/p95/p99 land near these values |
| failure | `10` | 10% of responses are HTTP 500 |
| | `10:3` | 10% ± 3 percentage points |

Each key gets its own setting through the mocker's per-key flags. Keys of one provider can therefore behave differently, which exercises Bifrost's weighted key load balancing.

## Flags

| Flag | Default | Description |
| --- | --- | --- |
| `-bifrost-url` | `$BIFROST_URL` | Bifrost base URL (required) |
| `-api-key` | `$BIFROST_API_KEY` | API key, if Bifrost requires one |
| `-api-key-header` | `Authorization` | header that carries the API key |
| `-no-inference-auth` | false | send the API key on management calls only |
| `-virtual-key` | `$BIFROST_VIRTUAL_KEY` | virtual key for inference requests |
| `-rate` | 50 | total requests per second, split evenly across providers |
| `-duration` | 30 | load duration in seconds; `0` sets up and verifies without load |
| `-providers` | 2 | number of providers, one mocker each |
| `-keys` | 2 | keys per provider |
| `-model` | gpt-4o-mini | model requested from every provider |
| `-latency` / `-jitter` | 0 / 0 | mocker latency and ± jitter in ms, for every key |
| `-provider-latencies` | | latency per provider, comma-separated, cycled |
| `-key-latencies` | | latency per key within each provider, comma-separated, cycled |
| `-failure-percent` | 0 | share of mocker responses that fail with HTTP 500 |
| `-big-payload` | false | mocker returns large responses (20k–50k tokens) |
| `-concurrency` / `-buffer-size` | 1000 / 5000 | Bifrost concurrency and queue size per provider |
| `-provider-timeout` | 30 | Bifrost's timeout for calls to the mocker, in seconds |
| `-max-retries` | 0 | Bifrost retries per request |
| `-provider-prefix` | smoke-mock | prefix for every provider name the test creates |
| `-mocker-bin` / `-mocker-dir` | auto | prebuilt mocker, or the source directory to build |
| `-mocker-bind` / `-mocker-host` | 127.0.0.1 / bind address | address the mockers listen on, and the address Bifrost uses to reach them |
| `-mocker-port` | 9100 | port of the first mocker; provider *i* uses port + *i* |
| `-verify-timeout` | 30 | seconds to wait for each provider to answer before load starts |
| `-request-timeout` | 60 | client timeout per request, in seconds |
| `-min-success` | 99 | minimum success percentage per provider for a pass |
| `-keep` | false | leave the providers in Bifrost after the run (the mockers still stop) |
| `-no-bifrost-logs` | false | skip reading Bifrost's own timings from its request logs |
| `-output` | smoke-results.json | JSON report path; empty to skip |
| `-config` | | JSON config file |

## Config file

Settings are applied in this order, each overriding the one before: flag defaults, then the config file, then flags given on the command line. The file uses snake_case names: `rate`, `duration_seconds`, `provider_count`, `provider_latencies_ms`, `verify_timeout_seconds`, `min_success_percent`, `keep_providers`, `bifrost_logs`, `output`, `api_key_header`, `inference_auth` and `mocker` (`bin`, `dir`, `bind`, `host`, `base_port`).

`defaults` applies to every provider. `providers` lists the providers one by one, and any field a provider leaves out falls back to `defaults`. When the file lists providers, `provider_count` is ignored.

| Provider field | Example | Notes |
| --- | --- | --- |
| `name` | `"fast"` | becomes `smoke-mock-fast` |
| `keys` | `3` | |
| `latency_ms` | `100`, `"100:20"` | default for every key |
| `key_latencies_ms` | `[50, "200:20"]` | per key, cycled |
| `failure_percent` | `5` | default for every key |
| `key_failure_percents` | `[0, 10]` | per key, cycled |
| `key_weights` | `[2, 1]` | Bifrost load-balancing weights, cycled |
| `big_payload` | `true` | |
| `concurrency`, `buffer_size` | `2000`, `10000` | |
| `timeout_seconds`, `max_retries` | `30`, `2` | |
| `mocker_args` | `["-tpm", "30"]` | extra mocker flags, passed through unchanged |

Key `n` of provider `smoke-mock-x` is named `smoke-mock-x-key-n` and has the value `sk-smoke-mock-x-n`. To target one key with other per-key mocker flags (such as `-latency-spike-keys`), pass that value in `mocker_args`.

## Leftovers

Every provider the test creates is named with `-provider-prefix`. If an interrupted run left a provider with the same name behind, the next run replaces it. The mocker logs are in a temporary directory; the test prints its path when it starts the mockers.
