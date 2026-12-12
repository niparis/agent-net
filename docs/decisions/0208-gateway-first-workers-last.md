# 0208 - The gateway runs first, workers and test suites last

**Status:** Built

## What the owner saw

The owner asked to give the gateway max priority. The gateway machine also runs workers and merger test suites. On 2026-12-12 its load was 51 on 16 cores, gateway slow events rose from tens to about 800 in ten minutes, and `session.upsert` took up to 280 seconds. One worker's test suite used about 14 cores.

## What we do

- The gateway service asks for the highest CPU and disk priority a user service can get.
- Every worker process tree and every `test-run` suite runs at the lowest.
- Each step is a capability check. No version gate, and nothing needs root.
- It does not matter what the work is. There is no rule for a language or a tool.

The settings are in [reference: priority](../reference.md#priority).

On Linux a nice value only ranks processes inside one cgroup. The gateway has its own service cgroup, so nice alone would not rank it against the workers. That is why the gateway has a weight and the work has a slice.

`test-run` had stopped lowering its suites, so that a merger's suite was not starved behind the workers. Both are now at the same lowest priority, so the suite is still not behind the workers.

## Not done

Admission, the test slot and the CPU target are unchanged.
