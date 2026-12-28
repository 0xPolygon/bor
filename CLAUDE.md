@AGENTS.md

## Rebroadcast scheduling

Queue-offer and acceptance accounting follows the rebroadcast ticker cadence. Test delayed callbacks and skipped ticks through the real pool loop; moving timestamps to callback wall time can silently double the retry interval.

## Peer serving bursts

Traffic burst overrides must not increase reply buffering beyond 128 slots and 32 MiB per queue. Each peer has two queues; test both at the largest accepted burst settings.
