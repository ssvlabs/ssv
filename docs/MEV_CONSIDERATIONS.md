## Getting started with `MEV` configuration

Bids for a block tend to grow the later into the slot it is requested, so to get the most out of MEV opportunities
Operator can make the SSV node wait a little before requesting a block. There are two settings for it, and the fork
active at the proposal's slot decides which one applies:

| | Before the Gloas fork | From the Gloas fork on (ePBS) |
|---|---|---|
| Setting | `ProposerDelay` (or `PROPOSER_DELAY` environment variable) | `ProposerDelayEPBS` (or `PROPOSER_DELAY_EPBS` environment variable) |
| Default | 0 (no delay) | 0 (no delay) |
| Block should reach the network by | 4s after slot start | 3s after slot start |
| Recommended | start with 300ms, go up to ~800ms if your blocks arrive quickly | start with 0, go up to 500ms, and keep the delay plus the block fetch time under ~1.3s |
| Details | [approach 2](#approach-2) | [From the Gloas fork on](#from-the-gloas-fork-on-proposerdelayepbs) |

```yaml
ProposerDelay: 300ms
ProposerDelayEPBS: 100ms
```

The node switches from one to the other at the fork by itself, but the value isn't carried over: Operator that sets
only `ProposerDelay` proposes with no delay from the fork on. Both can be set ahead of the fork.

Both settings work the same way:
- The higher the delay is, the higher the chance of missing Ethereum block proposal will be. Start low and increase it
  gradually.
- The delay counts from slot start. With 300ms the node requests a block 300ms into the slot, or as soon as the RANDAO
  signature is ready if that takes longer.
- Every Operator of the cluster waits out its own delay on every proposal, whether it leads the round or not, and joins
  consensus only after it has fetched its own block. The cluster can't decide on a block until a quorum of its Operators
  has got that far, so agree on one value across the cluster.

### Important Safety Limitation

**The SSV node will refuse to start if ProposerDelay is set higher than 1s without explicit confirmation.**

If you attempt to use a ProposerDelay value higher than 1s, the node will exit with an error message. 
If you understand the risks and want to proceed anyway, you must also set the `AllowDangerousProposerDelay` flag:

```yaml
ProposerDelay: 2000ms
AllowDangerousProposerDelay: true
```

Or using environment variables:
```bash
PROPOSER_DELAY=2000ms ALLOW_DANGEROUS_PROPOSER_DELAY=true ./bin/ssvnode start-node
```

**Warning:** Using ProposerDelay values higher than 1s significantly increases the risk of missing block proposals, 
which can result in penalties and lost rewards.

As per the notes in other sections of this document `ProposerDelay` depends on a number of things, to find
the best value Operator might want to start with lower values like 300ms gradually increasing it up.

`ProposerDelayEPBS` has the same 1s limit, but no flag to go past it. The node also logs a warning at startup when it is
higher than 500ms.

## MEV considerations & SSV proposer-duty flow background

To understand how MEV fits with the SSV cluster, here is some background on the SSV proposer-duty flow. This section
describes the flow before the Gloas fork, see [below](#from-the-gloas-fork-on-proposerdelayepbs) for what changes with it:
- SSV node participates in the pre-consensus phase to build RANDAO signature that will be used when 
  requesting block from Beacon node (let's say it takes `RANDAOTime`)
- SSV node (all nodes in the cluster really to handle round-changes, but current round Leader 
  specifically) requests blinded block header from Beacon node which in turn "proxies" this request 
  to MEV-boost that runs with some pre-configured timeout (call it `MEVBoostRelayTimeout`)
- MEV-boost sends multiple requests to Relays it knows about and waits until that 
  `MEVBoostRelayTimeout` time to choose the best block (based on the corresponding bid)
- SSV node receives the response with the chosen block header and goes through QBFT consensus phase 
  to sign it as Validator (let's say it takes `QBFTTime` at most - we can estimate it 
  statistically with some probability/confidence)
- QBFT consensus phase might require several rounds to complete in case there is a fault with the
  chosen round leader. For the proposer each round can take up to its round budget (call it
  `ProposerRoundBudget`), counted from the Operator's own QBFT start: 1.5s since
  [SIP-102](https://github.com/ssvlabs/SIPs/blob/main/sips/qbft_round_timeouts_glamsterdam.md). There are 2 rounds at
  most (the instance stops after round 2 and peers reject later rounds), so if round 1 doesn't complete within the
  budget another leader will be chosen to try and complete QBFT in round 2
- once QBFT completes successfully, Operator needs to submit the signed block to Beacon node to 
  propagate it throughout Ethereum network (call it `BlockSubmissionTime`)
- there is some time spent on executing various code to "glue" this whole thing together 
  that's small but still matters (call it `MiscellaneousTime`)

and so this means for the best SSV cluster operations we want the following condition to always hold true:
```
RANDAOTime + MEVBoostRelayTimeout + QBFTTime + BlockSubmissionTime + MiscellaneousTime < 4s
```
if this equation doesn't hold, Validator will likely miss his opportunity to propose the block: attesters vote 4s after
slot start, and a block that few of them have seen by then is likely to be reorged out by the next proposer. It isn't a
hard cut-off: on mainnet, blocks decided 0.5s to 1s before that deadline still landed ~98% of the time, blocks decided
later than that ~70%, and blocks decided after it never did (see Appendix A of
[SIP-102](https://github.com/ssvlabs/SIPs/blob/main/sips/qbft_round_timeouts_glamsterdam.md))

and so the most straightforward approach to extract highest MEV is (and it probably works out-of-the box 
with SSV nodes already, but with caveats mentioned below):

### approach 1

To set `MEVBoostRelayTimeout` as high as possible, and have plenty of Relays 
(MEV-boost is configured with) so that Relays themselves decide "how much time they want to wait 
since Slot start before replying with a block/bid" - some Relays would be fast to reply but not 
as profitable as those that withhold for longer

^ the problem of this approach is that SSV node Operator might not be able to find/choose Relays 
that fit his MEV desires (maybe he can only use those that respond right away without any additional 
delay for the sake of higher MEV)

thus an alternative approach would be:

### approach 2

To introduce an additional configurable delay `ProposerDelay` SSV Operator can set so 
that it will work nicely even with Relays that "reply as fast as possible", the equation from above 
becomes:
```
max(RANDAOTime, ProposerDelay) + MEVBoostRelayTimeout + QBFTTime + BlockSubmissionTime + MiscellaneousTime < 4s
```
(`ProposerDelay` counts from slot start, so RANDAO signature is collected while waiting it out)

plugging in some realistic numbers into that ^ formula we get a rough estimate of ~2.3s for `ProposerDelay`:
```go
const randaoTime = 100 * time.Millisecond
const mevBoostRelayTimeout = 200 * time.Millisecond
const qbftTime = 350 * time.Millisecond
const miscellaneousTime = 150 * time.Millisecond
const blockSubmissionTime = 1000 * time.Millisecond
const proposerDelay = 4*time.Second - mevBoostRelayTimeout - qbftTime - blockSubmissionTime - miscellaneousTime
```
but on top of that, another consideration Operator needs to take into account is the QBFT round timeout. The proposer's
round timer starts with its QBFT instance, i.e. after RANDAO, `ProposerDelay` and block retrieval, so an Operator's own
`ProposerDelay` does not eat into its own round 1. It does eat into the round 1 of cluster peers that run a smaller
`ProposerDelay` (0 by default): they start their QBFT instance, and its round timer, earlier. With the values listed
above, that only matters for a `ProposerDelay` over ~1.1s, past the 1s startup limit. What `ProposerDelay` does limit is
recovery from a round change: in the worst case round 1 times out, and round 2 still has to decide and the block still
has to be submitted before the 4s deadline:
```
max(RANDAOTime, ProposerDelay) + MEVBoostRelayTimeout + ProposerRoundBudget
  + QBFTTime + MiscellaneousTime + BlockSubmissionTime < 4s
```
and with the values listed above this gives us `ProposerDelay` value of ~800ms.

Therefore, we consider ~800ms to be the maximum reasonable value for `ProposerDelay`, going beyond that value might
result in missed block proposal whenever a round change happens. And that is only if blocks arrive as quickly as assumed
above. Whatever they take on top of 200ms has to come off `ProposerDelay` (the `got beacon block proposal` log line shows
it as `took`), and that can be a lot: MEV-Boost waits for slow Relays for up to 950ms by default, and on mainnet SSV Labs'
own Operators started consensus ~1.1s into the slot (median) with no delay at all, as measured for
[SIP-102](https://github.com/ssvlabs/SIPs/blob/main/sips/qbft_round_timeouts_glamsterdam.md).

A cluster that rolled back to the pre-SIP-102 round budget of 2s (`LegacyProposerRoundTimeout`) has only ~300ms. That
applies to the cluster as a whole: the rollback takes effect once at most `f` of its Operators still run the 1.5s budget.
Until then all of them move to round 2 after ~1.5s, where those that rolled back stay for 2s instead of 1.5s.

**To enforce proposer safety limits, the SSV node will automatically prevent startup if ProposerDelay exceeds 1s 
unless the Operator explicitly acknowledges the risk by setting `AllowDangerousProposerDelay: true`.**

## From the Gloas fork on: `ProposerDelayEPBS`

With ePBS the beacon node picks a builder's bid by itself, and
[MEV-Boost is no longer needed](./EXTERNAL_BUILDERS.md#mev-boost-and-commit-boost-after-gloas). When the SSV node requests
a block, the beacon node chooses between the bids builders have gossiped so far, the bids it requests from the builders
configured in `Builders` (if any), and its own local block. `ProposerDelayEPBS` sets how long to wait before making that
request. There is less time to spare than before the fork, because attesters vote 3s after slot start instead of 4s.

### Picking a value

What matters is how far into the slot consensus starts, which is `ProposerDelayEPBS` plus the time it takes the beacon
node to return a block (call it `BlockFetchTime`). **We recommend keeping the two together under ~1.3s:**

| Consensus starts | If round 1 decides (~99.8% of proposals) | If round 2 is needed (~0.2% of proposals) |
|---|---|---|
| by ~0.8s | block lands | block usually still lands |
| by ~1.3s | block lands | block is often too late |
| by ~2s | block usually lands, with little time to spare | block is too late |
| after ~2s | block is at risk | block is too late |

`BlockFetchTime` depends mostly on whether you use direct builders:
- Without `Builders` the beacon node chooses from what it already has, which is usually quick.
- With `Builders` it also waits for the builders to answer. The builder specification gives them 500ms, but the whole
  request can take longer: in our first proposals on Hoodi with five builders configured, blocks arrived between 0.9s and
  2s into the slot ([issue #3122](https://github.com/ssvlabs/ssv/issues/3122)). That leaves no room for a longer delay.

So start with no delay and look for `got gloas beacon block proposal` in the logs of a few proposals. That line is logged
right before consensus starts: its `took` field is `BlockFetchTime`, and its `time_into_slot` field is how far into the
slot consensus starts. If that is well below ~1.3s, increase `ProposerDelayEPBS` in small steps, e.g. by 100ms.

The limits enforced at startup follow from the same rule:
- Above 500ms the node logs a warning, because such a delay only fits when the beacon node returns a block in less than
  ~0.8s.
- Above 1s the node refuses to start. Even 1s only fits when the beacon node returns a block in less than ~0.3s, so treat
  it as a backstop rather than as a value to aim for.

If some Operators of your cluster use a remote signer, also see
[this limitation](./EXTERNAL_BUILDERS.md#local-block-building-with-a-remote-signer) of locally built blocks.

### Where these numbers come from

The equation from [approach 2](#approach-2) turns into:
```
max(RANDAOTime, ProposerDelayEPBS) + BlockFetchTime + QBFTTime + MiscellaneousTime + BlockSubmissionTime < 3s
```
`BlockSubmissionTime` is shorter than before the fork, because the block no longer carries the execution payload (it is
revealed separately, later in the slot). We measured it on Hoodi, on the ~13,500 blocks of December 27-28, 2026, in the
public [Xatu data](https://github.com/ethpandaops/xatu-data) of ethPandaOps, which covers ~20 nodes. Once a block had
appeared on the network, 90% of these nodes imported it within ~0.6s in a typical slot, and in 9 slots out of 10 within
~0.8s. That is about a third less than on Hoodi before the fork. With 800ms, and the same `QBFTTime` and
`MiscellaneousTime` as above, the equation leaves ~1.7s for `ProposerDelayEPBS + BlockFetchTime`.

The limits in the table come from this and from how round changes work:
- **~1.3s:** round 2 starts 1.5s after round 1, so it can only start before the 3s deadline if consensus started by 1.5s
  (by 1s in a cluster that rolled back to the 2s round budget with `LegacyProposerRoundTimeout`). ~1.3s leaves a margin on
  top, and it is also the consensus start SIP-102 designed the 1.5s round budget for.
- **~0.8s:** blocks decided at least 0.5s before the deadline landed ~98% of the time or more on mainnet. Round 2
  typically decides that early, by ~2.5s, if consensus started by ~0.8s. We don't aim for this, as it means giving up
  better bids on every proposal for the sake of the few that need a second round (~0.2% of mainnet proposals in SIP-102's
  data).
- **~2s:** round 1 is usually faster than the 350ms assumed above (on mainnet it took less than 200ms in 99% of cases), so
  a start between ~1.7s and ~2s usually works out too. Past ~2s, less than ~0.8s is left for the block to spread even
  then.

These are Hoodi measurements. Before the fork blocks spread at least as fast on mainnet as on Hoodi, but we will only know
how mainnet behaves with ePBS once it forks, so keep an eye on your proposals when it does.
