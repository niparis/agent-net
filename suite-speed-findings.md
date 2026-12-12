# Test suite speed: working notes

Temporary file for the handover. Drop this commit before merge.

Source: CI artifacts and step times of run 48972126389 (merge train, no -race)
and run 48971435586 (race run on main). 2026-12-12.

## Where the time goes

Most of a CI job is not tests.

| Job | Cache restore | Test step |
|---|---|---|
| daemon shards (train) | 119 to 204s | 112 to 137s |
| gateway shards (train) | 111 to 211s | 10 to 29s |
| setup, tui (train) | 175 to 177s | 19 to 25s |
| agent-net (train) | 176s | 75s |
| checks (train) | 173s | vet 32s, darwin build 161s |
| daemon shards (race) | 145 to 177s | 434 to 567s |
| test-other (race) | 646s | 92s |

The cache was 4.9 GB compressed. It was 0.7 GB on 11-28.

## Test seconds per package (sum of top level tests)

| Package | Tests | Train | Race |
|---|---|---|---|
| internal/daemon | 2322 | 659 | 3500 |
| internal/gateway | 1695 | 154 | 1694 |
| cmd/agent-net | 111 | 62 | 91 |
| internal/tui | 1030 | 7 | 61 |
| internal/setup | 165 | 9 | 35 |

Slowest 25 as a share: train 198 of 892s (22.2%), race 611 of 5381s (11.4%).
The rest is spread thin: in the train run, 2010 daemon tests under 0.5s hold
248s, 194 at 0.5 to 1s hold 132s, and 77 at 1 to 2s hold 104s.

## 25 slowest, train run (seconds)

| s | package | test |
|---|---|---|
| 58.80 | cmd | TestMCPDetectsBinaryReplacementWithoutDaemonRestart |
| 15.30 | daemon | TestWorkerResumeQueuedAtCapAndRestartsWhenSlotFrees |
| 14.20 | daemon | TestMCPHostStopKillsStubbornServer |
| 9.93 | daemon | TestCodexHelloWaitsForServer |
| 9.68 | daemon | TestClaudeCTODeliveryRetryKeepsTheSender |
| 6.77 | daemon | TestWorkerStartFailures |
| 5.37 | daemon | TestCodexShimSendsAsItsThread |
| 5.20 | daemon | TestCTOCodexIdleWithHistoryAnswersTheHandover |
| 5.19 | daemon | TestWorkerMessagesKeepItAlive |
| 5.13 | daemon | TestSessionStartAgyForgetsStartWhenPaneCloses |
| 5.10 | gateway | TestCharterWriteSkipsConnectionsWithoutWebsocket |
| 5.08 | gateway | TestOtherBroadcastsSkipConnectionsWithoutWebsocket |
| 5.06 | gateway | TestCharterBroadcastStopsWithTheGateway |
| 4.95 | daemon | TestCTOCodexModelLayerHandover |
| 4.59 | daemon | TestAgyWorkerHandbackFilesAfterRestart |
| 4.55 | daemon | TestCTOHarnessConversations |
| 4.51 | daemon | TestAgyWorkerHandbackFilesSnapshotOnce |
| 4.41 | daemon | TestAgyCheckedHandbackSurvivesARestart |
| 4.39 | daemon | TestAgyWorkerHandbackFiles |
| 3.59 | daemon | TestOpenCodeCTODeliveryHeldWhileBusy |
| 3.48 | daemon | TestOpenCodeCTOStopDoesNotWaitForAHungSave |
| 3.41 | daemon | TestCodexCTOStopDoesNotWaitForAHungSave |
| 3.16 | daemon | TestOpenCodeWorkerWithoutPluginStepsNamesOpenCodesLogAndSetup |
| 3.16 | daemon | TestOpenCodeWorkerNamesThePluginStepItStoppedAt |
| 3.16 | daemon | TestCTOCodexThreadWithoutTurnsHasNoModelLayer |

## 25 slowest, race run (seconds)

| s | package | test |
|---|---|---|
| 121.83 | daemon | TestQueuedWorkerTaskArrivesOnRunningWorker |
| 78.10 | cmd | TestMCPDetectsBinaryReplacementWithoutDaemonRestart |
| 34.53 | daemon | TestClaudeCTODeliveryRetryKeepsTheSender |
| 31.52 | gateway | TestDeliveryAdaptersMatchMaturityFixtures |
| 30.98 | gateway | TestCoalesce25CallerVerifyTasksWithCallerDeliveryEdgeGiveOneBatch |
| 30.78 | gateway | TestRefreshRotationLimitIsPerFamilyAndPerDay |
| 29.20 | gateway | TestChangeListFiltersAndPages |
| 21.37 | daemon | TestWorkerStartFailures |
| 20.75 | gateway | TestNotesReadUsesTheNoteIndexAndStaysFastWithManyJudgments |
| 18.21 | daemon | TestWorkerResumeQueuedAtCapAndRestartsWhenSlotFrees |
| 17.21 | daemon | TestCTOHarnessConversations |
| 16.16 | daemon | TestWorkerContinueLinksTaskAndCountsRework |
| 14.84 | daemon | TestMCPHostStopKillsStubbornServer |
| 14.77 | daemon | TestWorkerRateAskEveryFifth |
| 13.63 | gateway | TestStepTaskContracts |
| 13.19 | gateway | TestMergeDaemonAncestryProof |
| 12.20 | daemon | TestAgyWorkerFailures |
| 12.07 | daemon | TestOpenCodeCTODeliveryHeldWhileBusy |
| 11.77 | daemon | TestContinueAfterCleanupRestoresTheBranch |
| 11.71 | gateway | TestCachedReadsAreInvalidatedByEveryDeclaredTable |
| 11.69 | gateway | TestCoalesce25ChangesReleaseThenVerifyGiveAtMostTwoMessages |
| 11.36 | daemon | TestCTOEventsKeepTimelineAcrossHarnessSwitchesAndRestart |
| 11.26 | daemon | TestAgyWorkerRestart |
| 10.93 | daemon | TestWorkersQueryOfOneOwnerDoesNotFetchEveryAgent |
| 10.88 | gateway | TestEveryReaderAgreesOnTheLead |

## Left to look at

- TestWorkerResumeQueuedAtCapAndRestartsWhenSlotFrees: a flat 15 to 18s in CI,
  with and without -race. Cause not found.
- Three gateway websocket tests at 5.1s each. They look like one fixed 5s wait.
  Not read yet.
- TestCodexHelloWaitsForServer (10s), TestClaudeCTODeliveryRetryKeepsTheSender
  (10s, 35s race).
- 582 of 2336 daemon tests call t.Parallel. The serial ones hold 436 of 659s.
  Running two test processes per daemon shard is an option.
