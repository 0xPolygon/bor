# Sequence publishing and transaction visibility

A mining node with `sequencer.enabled = true` publishes its complete transaction
order to the sequence store before sealing. Consumers can expose that data in
their pending and preconfirmation APIs. This stream supports public transactions.

A sequence producer must set both `accept-private-tx = false` and
`relay.enable-private-tx = false`. Bor rejects incompatible settings before
initializing the backend. To produce blocks containing private submissions,
disable `sequencer.enabled` on that producer and use ordinary block publication.
Do not send private submissions to a sequence producer.

Non-mining sequence consumers can still relay private submissions to ordinary
producers configured to accept them. Disabling sequencing does not disable block
production or change consensus rules.

Skipping a private transaction in the stream is insufficient: the published
order must match the sealed block. Supporting both features on one producer
requires a protocol that preserves the complete commitment without exposing
private transaction bytes before ordinary block publication.
