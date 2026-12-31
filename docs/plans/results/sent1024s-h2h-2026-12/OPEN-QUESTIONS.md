# Open questions for the owner — sent1024s head-to-head, DRAFT v7, 2026-12-08

Three kinds of entry:

- **Decided by the owner on 2026-12-08:** Q1, Q2, Q3, Q4, Q5, Q6, Q7, Q9. Kept with the decision.
- **Open for the owner: none.**
- **Settled by the drafter; the owner may override:** Q8, Q10, Q11, Q12, Q13. Each states its reason.

## Q1. Does the equal-context test gate the decision, or qualify it? (`HB_ROLE`)

**Decided by owner 2026-12-08: option B (qualifier).** HB and E_B are always printed and choose the
wording; they do not gate. What option A would have decided is printed in the sentence as information.

This is the decision that most changes what the study can find. The owner approved *reporting* the
equal-context comparison; draft v1 made it a gate. The two options differ by one switch (PREREG §4.1):

| | option A: gate | option B: qualifier |
|---|---|---|
| what HB and its reverse E_B do | steps of the sequence: failing either keeps S | always computed and printed; they choose the sentence's wording, not the decision |
| what clears sent1024s | non-inferior at equal depth **and** at equal context, S not better at either, and fewer stored chunks | non-inferior at equal depth, S not better at equal depth, and fewer stored chunks |
| sentence when the budget match fails | "S stays: … not at equal context" | "cleared **at equal depth only** … this is not a finding that sent1024s retrieves as well as S" |
| chance of clearing if the arms are truly equal at equal depth (discordance 0.10, k\* = 10) | 0.000 to 0.001 | 0.79 to 0.81 |
| … if sent1024s is truly +1.0 point better | 0.03 to 0.04 | 0.99 |
| … truly +2.0 | 0.38 | 1.00 |
| … truly +3.0 | 0.87 | 1.00 |

([PWR] `joint_clearing.rows`; the ranges are bounds, because the two contrasts are measured on the same
questions.)

**Why option A is so strict.** Under S, ranks 6 to 10 add 2.85 points (58 of 2,035 questions, from 82.85 %
to 85.70 %). If S's matched depth is 10, sent1024s at five chunks has to make up that gap, so "non-inferior
at equal context" is in effect "better than S by about +2.2 points at equal depth" (an observed hit@5 of
about 85.1 %), and the test has power 0.80 only for a true advantage of about +2.8 points ([PWR]
`joint_clearing.what_HB_needs`). The only earlier evidence, on fixed-token chunks, was −0.29 at equal depth
and −4.18 at equal context. Under option A the likely outcome, *S stays*, is known before two ingests are
spent.

**Recommendation: option B.** It answers the question that was approved (non-inferiority at equal depth,
and what is saved), and it cannot hide the context cost: the context ratio and the equal-context
difference are in every sentence, and a failed budget match forces the words *at equal depth only*. Option
A is the right choice if the owner's real question is "may sent1024s replace S with no loss per token of
context"; then the study should be approved as a superiority test in that knowledge, or not run. Under
either option the sentence prints what the other would have decided.

## Q2. `min_piece` for sent1024s: 256 or 128?

**Decided by owner 2026-12-08: 256.** The census still reports what 128 would have changed, as a
description.

**Recommendation: 256.** S's 128 is the code's default, a quarter of the target, so the adopted spec scaled
to 1,024 is 256, and 256 is what a create records when it changes only the size. It also keeps `min_piece`
at one fifth of the ceiling, as in S. The cost: more short sibling sections are merged into one chunk.
Keeping 128 would change fewer things between the arms, but pieces of 128 to 255 tokens would then stand
alone at an eighth to a quarter of the target. The census (PLAN P2) chunks the corpus under both values and
reports how many chunks differ and the truncation share under each, as a description. Only 256 is built.

## Q3. Reuse the h2h's S collection, or rebuild S beside sent1024s?

**Decided by owner 2026-12-08: rebuild S beside sent1024s, and re-retrieve the old S collection as a
continuity check.**

**Recommendation: rebuild, and re-retrieve the old collection as a continuity check.** Cost is half of the
question, and S's recorded cost (wall time taken with a second arm running, a store that has aged a month)
is not comparable with a fresh sent1024s build. The price is one more ingest of 241,930 records and one more
collection of about 768 thousand vectors on `<dev tenant>` (about 12.6 GB of raw vectors; PLAN P4 checks
the free space). Reuse would be valid for the retrieval comparison alone under the h2h's gates; it could
not answer "what does it save" cleanly.

## Q4. The form of the budget-matched test

**Decided by owner 2026-12-08: k\*, with the ten-deep figure printed beside it.**

As it stood before the decision: it matters in a different way than at first. With HB as a qualifier and cost order B, Q4 can no
longer change the decision. It now decides three printed things: (1) **the headline wording**: whether a
clearing is unqualified (row 1) or reads *at equal depth only* (rows 2 to 4). If the arms are about equal per
slot, the nominal k = 10 makes the qualifier almost certain (unqualified chance at most 0.001 at
discordance 0.10), while a smaller k\* makes an unqualified clearing easier by an amount no committed
artifact gives; (2) the printed "had it been a gate" decision; (3) the printed order-C decision, which
uses lower(D_B) > 0. Because the qualifier is now the only place the context cost shows, the choice
between a lenient and a strict match deserves the owner's attention more than before.

The OA eval defines context tokens per depth but no hit rate at a token budget, so a token-budget metric
would be new here. The draft makes the **depth-matched** test primary and hit @ 2,000 estimated tokens
secondary.

1. **k\* or the nominal k = 10.** The draft sets S's depth to k\*, the depth at which S returns about as
   much text as sent1024s at k = 5, per setting, and prints the nominal pair (hit@5 against hit@10) beside
   it. How much text the arms really return is measured at the run; if the ratio is under 2, k = 10 gives S
   more text than sent1024s had. **Recommendation: k\*.** The nominal pair is stricter and is exactly what
   was approved; if the owner prefers it, HB becomes "hit@5 against hit@10" with the ratio printed.
2. **The fallback.** If the matched pair is not matched (R outside 0.80…1.25), HB is tested at a token
   budget equal to sent1024s's own context, and if that cannot be evaluated either, HB is
   not evaluable and the sentence says so. **Recommendation: accept**; the alternative is retrieving deeper than `top_k` 10,
   which changes the frozen request.
3. **hit @ 2,000 tokens stays secondary.** It asks whether sent1024s holds up at today's context size, a
   different question from HB's. **Recommendation: keep it secondary** on its first use, with a fixed
   clause in the sentence when it fails.

## Q5. Cost order, and dropping the ctx@5 threshold rule

**Decided by owner 2026-12-08: cost order B (stored chunks).** Consequence, with Q1 = option B: context
cost has no say in the decision and is carried by the sentence only (PREREG §4.2).

**Recommendation: order B (stored chunks), as ruled for the h2h.** Under order B, when the retrieval steps
do not separate the arms, the arm that stores fewer chunks is cleared; under order C (context per query) S
stays. Both are always printed. Under option B of Q1 the cost order matters more, because HB no longer
guards the context side: order B with option B means a sent1024s that only matches S per slot is cleared
"at equal depth only". If the owner wants context cost to decide, the consistent choices are option A, or
option B with order C.

The h2h's ctx@5 rule (an arm returning more than 1.5× the baseline's context must clear +2.0 points instead
of −2.0) is **not** carried over: at 1,024 tokens it fires by construction and would turn the approved
non-inferiority question into a superiority test. That is the same effect option A has through HB. Keeping
the rule under option B would bring the gate back by another route.

## Q6. The reranker window

**Decided by owner 2026-12-08: proceed and state it.** If sent1024s is cut more than S by over 1 percentage
point, the study goes ahead and the decision sentence states both shares and the difference. The window is
established by the 20-pair probe (PLAN P1), which still needs the owner's go when it is run.

1. **How it is established.** The repository's default is 4,096 tokens; the deployed value is not in the
   repository and `/health` does not report it. The draft now requires a behavioural probe of at most 20
   pairs against the sidecar (PLAN P1), repeated before retrieval, with management's statement beside it.
   That is a small live call on a shared service and needs the owner's go. A `max_length` field in the
   sidecar's `/health` would settle it for every later study and is worth an issue; it is not part of this
   one.
2. **As drafted before the decision, the rule was a stop on the difference between the arms** (now a
   required statement, not a stop): the freeze would have stopped if the share of sent1024s
   chunks over the window exceeds S's share by more than 1 percentage point, on the corpus figure or on the
   sentinel figure with glossaries, for the arm that is built. **Recommendation if it
   stops: proceed and say so in the decision sentence**, because the decision is about the served path.
   The reranker and its window are not changed in either case.
3. Testing the reranker that now exists on another host is possible future work as a separate arm with its
   own pre-registration.

## Q7. Tools image and server version

**Decided by owner 2026-12-08: build twice on v1.6.24-b1** (option C below). Each arm is built twice on
the tools image v1.6.24-b1, four ingests in all. Build 1 is primary and carries the decision; build 2 is
descriptive: the between-build spread of the cost figures, a determinism check (a flag), and one
replication figure from setting (a). It has its own go and can be dropped (PREREG §2.4, PLAN R3b). A cost
difference is called a saving only when the two arms' build ranges do not overlap.

How the question got here: the owner first answered "do both", which could not be applied as given. The answer was read
as: the decision pair on the tools image v1.6.24-b1, plus a descriptive replication pair (S and sent1024s) on
the newest released tools image. **v1.6.24-b1 is the newest released tools image**, so the two pairs
would be the same pair:

- `cwl/tool-image.receipt.json` on `main` names `ragstack-tools-v1.6.24-b1.sif`. v1.6.25 is a server
  release that stamps the workflows to that image; v1.6.26 is a version bump for the control tool. No tools
  image is recorded for either and no later tag exists.
- The segmenter does not differ: images from tools v1.6.16 on carry Punkt, v1.6.24 among them. Punkt
  against the regex segmenter on this spec was the h2h's H3 (−0.15 points, 99.2 % of chunk ids shared).
- Between v1.6.24 and `main`, the files that cut text and make chunk ids are identical (PREREG §2.1).
  What changed since is extraction, dispatch and store code.

What the owner can choose:

| option | what it is | what it would show | cost |
|---|---|---|---|
| **A. one pair, v1.6.24-b1** (the draft before the decision) | nothing added | — | none |
| B. cut a new tools image from `main`, then a replication pair on it | a release step first (a tools tag and a stamped image; an owner and management action outside this study), then two more ingests | whether the newer build and store code give the same chunks and the same retrieval; expected: identical chunk ids, so nothing about chunking | two more ingests (about an hour of GoWe wall time each on the h2h's record), about 25 GB more raw vectors (2 × up to 767,984 × 4,096 × 4 bytes), two more collections, a new study workflow text that has to pass the sentinel checks |
| C. a replication pair on the **same** image | a second, independent build of both arms | whether the ingest and the result reproduce (build-to-build variance of the cost figures, which one build cannot give) | as B, without the release step |

**The drafter's recommendation had been A; the owner chose C.** If the owner's aim was to know whether the result holds on what the fleet will run
next, that is best asked when a new tools image exists, as a short replication under its own
pre-registration. If the aim was variance in the cost figures, C answers it. If a replication pair is
added under B or C, it would be descriptive only: its own go, droppable without touching the decision
pair, and a fixed clause in the sentence saying whether it agrees. (As first drafted this paragraph named
a self-consistency check "in place of G1a"; that is superseded by PREREG §2.4: build 2 must reproduce
build 1's chunk ids, as a flag.) Power and the decision table do not change.

## Q8. Secondary arms

**Settled by the drafter; the owner may override: ft1024o0, ft512o0 and S-prev are re-retrieved if their
collections still exist with their recorded counts; a missing one is dropped with its contrasts.** Reason:
they cost 29,244 retrieval calls (3 arms × 4 settings × 2,437) and no ingest, none enters the decision, and
they are the only link between this run and the exploratory size result. Whether the collections exist is
read at P4 (no live call was made for this draft).

## Q9. Power at equal depth

**Decided by owner 2026-12-08: run.**

At the planning discordance of 0.10 the equal-depth test passes with power 0.81 if the arms are truly equal
and 0.30 if sent1024s is truly 1 point (about 20 of 2,035 questions) worse; at 0.15 the first figure is
0.64, at 0.20 it is 0.52. The decision set cannot grow. **Recommendation: run, keep the 2.0 margin, and
report a failed H1 at a discordance above 0.15 as unresolved.** At the other end, a discordance below 0.014
makes the pooled bound unable to fail; the draft says so in the sentence, and stops before the freeze for an owner
ruling if 90 % or more of sent1024s's chunks are also S chunks. The discordance of the fixed-token
1,024-vs-512 pair sits in a private score file; committing that one aggregate would replace the
back-derived 0.12 with a measured value.

## Q10. G1b as a flag, not a gate

**Settled by the drafter; the owner may override: G1b is a flag.** The decision is void when the rebuilt S
does not have the h2h's chunk ids (G1a); a retrieval difference between the rebuilt S and the old
collection (G1b) is printed in the sentence and voids nothing. Reason: both decision arms are fresh, so
their paired difference does not depend on the old collection; a G1b difference says the serving stack
moved since the h2h, which is information, not a defect of this comparison.

## Q11. What "cleared" means, and what is kept

**Settled by the drafter; the owner may override.**

1. The positive outcome is "sent1024s is cleared to replace S", not "deploy sent1024s". Reason: changing
   the adopted default and the re-ingest plan needs the cost table and the qualifier read together, and
   that is an owner act outside a retrieval study.
2. Every copy of S (three with build 2: S-prev and the two builds) stays on `<dev tenant>` until the
   write-up is merged; then the owner names the ones to remove. Reason: a reviewer must be able to re-run the report, and no deletion happens without a go.

## Q12. Context tokens as chars/4

**Settled by the drafter; the owner may override: the rule uses the harness's estimate (chars/4); the
embedding tokenizer's real counts are reported beside it from the census.** Reason: it is the frozen
harness's field, the owner chose it for the h2h, and it is the same function for both arms, so k\* and the
ratios are not biased between them.

## Q13. Wording of the approved question: 2,437 questions

**Settled by the drafter; the owner may override: the decision is taken on the 2,035-question decision
set; all 2,437 questions are retrieved and the 2,335-question sensitivity set is reported beside it.**
Reason: 2,035 is the OA eval's frozen decision set and the h2h's (the 2,437 less ambiguous-gold and
repeated questions and the 300-question noise subset); deciding on 2,437 would bring back questions that
were excluded for cause and would break comparability with every earlier figure. Recommendation to the
owner: restate the approved question as "the h2h's question set (2,437 retrieved, decided on 2,035)".
