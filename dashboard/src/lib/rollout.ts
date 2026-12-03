import type { Alloc, Service } from './api'

export interface RolloutStatus {
  /** deploying is true while an alloc is being replaced or its successor is starting. */
  deploying: boolean
  /** updated counts allocs running at the desired hash. */
  updated: number
  /** total is the declared count. */
  total: number
}

/**
 * rolloutStatus derives deploy progress from the served spec_hash (v1.64)
 * and the allocs' own hashes; the planner's staleness rule, applied
 * client-side (internal/reconciler/plan.go): an alloc with a non-empty hash
 * differing from the desired one is being replaced; an empty hash is an
 * adopted record and never counts as stale.
 *
 * Works for a deploy from any source: restart, apply, GitOps, auto-update;
 * because all of them are exactly a spec-hash mismatch. Against an older
 * daemon that serves no hash, the answer is "not deploying", never a guess.
 */
export function rolloutStatus(desired: Service, allocs: Alloc[]): RolloutStatus {
  const total = desired.Count
  const hash = desired.spec_hash
  if (!hash || total <= 0) {
    return { deploying: false, updated: allocs.length, total }
  }

  // An alloc at an old hash that is 'backoff' or 'failed' is not being
  // replaced: its replacement is failing to start, on every pass, and the
  // record keeps the old hash because nothing took its place. Counting that
  // as a rollout showed "rolling out · 0/1" and locked every lifecycle button
  // for five minutes on each visit to a service that had been down for days
  // (v1.129) - the stale-hash twin of the crash loop below, and left out for
  // the same reason.
  const replacing = allocs.filter(
    (a) =>
      a.spec_hash !== undefined &&
      a.spec_hash !== '' &&
      a.spec_hash !== hash &&
      a.state !== 'backoff' &&
      a.state !== 'failed',
  )
  const updatedRunning = allocs.filter(
    (a) =>
      a.state === 'running' &&
      (a.spec_hash === hash || a.spec_hash === '' || a.spec_hash === undefined),
  )
  // A replacement that exists at the new hash but has not started yet: the
  // window between an old alloc's teardown and its successor coming up. 'init'
  // belongs here beside 'pending' (R32): a leader running its init sequence is
  // the longest part of a deploy on a service that declares one, and leaving it
  // out made the badge report the deploy finished while the migrations were
  // still running - with 'updated' short of 'total' and nothing to say why.
  // Still deliberately not 'backoff': an alloc crash-looping at the new hash is
  // a deploy that landed, and calling it "deploying" would disable the restart
  // button that clears it (R29).
  const pendingNew = allocs.filter(
    (a) => (a.state === 'pending' || a.state === 'init') && a.spec_hash === hash,
  )

  const deploying = replacing.length > 0 || pendingNew.length > 0
  return { deploying, updated: Math.min(updatedRunning.length, total), total }
}
