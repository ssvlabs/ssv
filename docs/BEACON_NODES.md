# Choosing beacon nodes

This page helps operators decide how many beacon nodes to connect to an SSV node, which clients to run, and in what order to list them.

The choice matters more from the Gloas (ePBS) fork on. Attestations are due earlier in the slot, and validators get a new duty: the payload timeliness committee (PTC) votes on whether a block's payload arrived in time.

## Recommended setup

- **Connect at least two beacon nodes that run different clients.** Nodes of the same client can fail at the same moment, so they don't reliably back each other up.
- **List the more stable node first.** Your PTC votes come from it.
- **Turn on weighted attestation data (WAD) and parallel submissions.** Without them, a beacon node that stops answering can make your attestations 5 seconds late, even when another node is healthy.

```yaml
eth2:
  # Separate the URLs with a semicolon.
  BeaconNodeAddr: http://more-stable-node:5052;http://other-client-node:5052
  WithWeightedAttestationData: true
  WithParallelSubmissions: true
```

[WAD.md](../beacon/goclient/WAD.md) describes the last two settings.

The first Gloas slot on Hoodi shows the difference. Beacon nodes of one client stopped answering for 8 to 17 seconds. SSV nodes that had only such a node failed every attestation and sync committee duty of that slot. SSV nodes that also had a node of another client, with WAD on, attested on time ([issue #3279](https://github.com/ssvlabs/ssv/issues/3279), with a timeline in [issue #3089](https://github.com/ssvlabs/ssv/issues/3089)).

## What a failing node costs

A beacon node that is stopped or still syncing is skipped right away. A node that hangs, or whose machine can't be reached, costs more, because the SSV node has to wait before it gives up on it. From Gloas on, with the default `eth2.CommonTimeout` of 5 seconds:

| Duty | How the nodes are asked | What a hanging node costs |
| --- | --- | --- |
| Block proposals | All at once, the first valid block is used | At most 0.5 seconds |
| Attestations, with WAD and parallel submissions | All at once, the best answer is used | 1.5 to 2 seconds, every slot |
| Attestations without these settings, and aggregation | One at a time, starting with the node in use, normally the first in the list | 5 seconds, once: the SSV node then stays with the node that answered |
| PTC votes | One at a time, in the order of the list | If it comes first, this operator's vote, every slot |

"Every slot" lasts until the node recovers. If a beacon node keeps hanging, stop it until it's fixed, because a stopped node costs nothing. If its machine stays unreachable, take the node out of the list and restart the SSV node.

One operator without an answer doesn't lose the validator's duty, because a quorum of the committee's operators (3 of 4, 5 of 7) is enough to complete it. The duty is lost when more operators are hit at once, for example because they share a beacon node or run the same failing client.

## Different clients within a committee

The operators of a committee agree on attestations and blocks through consensus, so their beacon nodes can run different clients. PTC votes skip that step. Each operator signs what its own beacon node reports, and the signatures combine only if a quorum of operators signed exactly the same data.

Clients treat a late block or payload differently, so two of them can report different data for the same slot. In a committee split 2-2 between two clients, neither side is then a quorum, and the vote is lost. On Hoodi, one such committee lost about 0.3% of its PTC votes this way in the first day after the fork.

**Mixed clients are fine**, and you don't need to change anything because of this:

- A lost PTC vote costs the validator nothing: the protocol has no reward or penalty for it.
- Mixed clients protect the validator's attestations. An operator refuses an attestation whose source or target epoch differs from what its own beacon nodes report ([majority fork protection](https://github.com/ssvlabs/SIPs/blob/main/sips/majority_fork_protection.md)), so a client that follows a wrong fork can't lock the validator onto it, unless a quorum of operators runs that client.

To keep that protection, vary the clients between operators, not just their order. With WAD on, every node in an operator's list counts: on a chain split, WAD follows the node that reports the highest epochs. That's the side most validators are on, right or wrong.

**If a committee still wants to avoid losing PTC votes**, a quorum of its operators can list the same client first. Two things to consider before doing that:

- The same quorum can then follow a bug in that client onto a wrong fork, and leaving that fork again risks slashing.
- An SSV node uses one list of beacon nodes for all of its committees, so this suits operators that always run together. If you run several such groups, use different clients in each, so that one client's bug doesn't reach all of them.
