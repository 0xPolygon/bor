# Prune chain history

The ```bor snapshot prune-history``` command removes block bodies, receipts and transaction indices older than the most recent `--keep` blocks from the ancient store. Headers, block hashes and state are kept, so the node keeps syncing, validating and serving recent data. Blocks below the cutoff are no longer served over RPC (error 4444) or p2p.

The node must be stopped. Pruning can't be undone: to get the history back, resync or restore a snapshot. Don't run it on nodes that serve historical RPC.

## Options

- ```datadir```: Path of the data directory to store information

- ```datadir.ancient```: Path of the ancient data directory

- ```keep```: Number of most recent blocks whose bodies and receipts are kept (at least 90000) (default: 0)

- ```keystore```: Path of the data directory to store keys