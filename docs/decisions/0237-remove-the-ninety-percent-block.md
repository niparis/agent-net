# 0237 - Remove the 90 percent quota block

Date: 2026-12-21

Status: Built. The owner asked for it on 2026-12-20.

## What the owner saw

The worker picker refused a provider once any of its quota windows passed 90
percent used. During uadd3 v0.2.132, claude and opencode-go were both at 91
percent used with 9 percent left, so neither could start a worker and the repo
fell to one worker for six hours.

## The owner's words

> "what is that bs with keeping 91% quota for opencode ?? what for ??"

## Decision

The 90 percent block is deleted. There is no replacement setting and no new
threshold. A window over 90 percent used keeps its pace reading, so the pace
room ranks the provider behind the others without removing it. A used-up
window still blocks a start through the locked exhausted check, and the worker
floor (decision 0026), the burn hold (decision 0144) and the pace ranking stay
as they were.

The optional gate step `block90` and its policy column are gone; a stored pick
record made before this decision may still name `block90`.
