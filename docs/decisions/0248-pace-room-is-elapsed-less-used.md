# 0248 - Pace room is elapsed less used

Date: 2026-12-26

Status: Built. The owner asked why OpenAI models were not picked.

## What the owner saw

The Codex week had reset three hours before. It showed 3 percent used at 1.9
percent elapsed. The pick recorded Codex as 6 points ahead of pace, with a
pace factor of 0.74. One point came from the reading. The other five came from
a fixed charge for one running Codex worker.

## The owner's words

> "why are openAI models not being used by workers now ?"

## Decision

A provider's pace room is the share of its window that has passed less the
share used. Workers that run now take nothing off it. This removes the five
points per running worker of decision 0026.

A running worker's use shows in the next quota reading. The burn hold
(decision 0144) still holds back a start that would run a provider out before
its reset.

## What it costs

A burst of starts no longer spreads across providers on its own. The starts
go by the same readings until the readings move.
