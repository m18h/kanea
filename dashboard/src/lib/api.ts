import { z } from 'zod'
import { ApiError, apiFetch } from './session'

/**
 * Wire schemas for everything the daemon sends.
 *
 * Parsed rather than cast. A `as ServicesResponse` would let a shape change in
 * the daemon surface as a blank screen or an undefined-property crash three
 * components away; a zod parse fails at the boundary and says which field.
 */

export const resourcesSchema = z.object({
  CPUMillis: z.number(),
  MemoryBytes: z.number(),
  PidsLimit: z.number().optional(),
})

export const exposeSchema = z.object({
  Domains: z.array(z.string()).nullish(),
  Port: z.number(),
  // Where the certificate comes from (R20). Empty means the node's
  // tls.default_mode decides, so this is not a value to render as "none".
  TLSMode: z.string().optional(),
  TLSName: z.string().optional(),
  // The pre-v1.33 spelling, still on records written before the upgrade.
  LetsEncrypt: z.boolean().optional(),
})

// A node port the edge binds for this service (R21, §7.2.2). A service can
// publish without being exposed: Jellyfin on :8096 with no domain is the case
// the feature exists for.
export const publishSchema = z.object({
  Port: z.string(),
  Host: z.number(),
  Mode: z.string().optional(),
  MaxConns: z.number().optional(),
})

// The declared autoscaling policy (§9.2). The outer key is PascalCase because
// Desired's field is untagged; the inner fields carry json tags.
export const scalingPolicySchema = z.object({
  min: z.number(),
  max: z.number(),
  metrics: z.array(z.object({ name: z.string(), target: z.number() })).nullish(),
  cooldown: z.string().optional(),
})

// One init container: a step run to completion before the task (R32). The
// The outer key is lowercase `init` like the inner fields: the whole feature
// is post-v1.84, so Desired's field carries a json tag - unlike the untagged
// PascalCase fields that predate the convention. The schema said `Init` until
// v0.31.1 and the picker never rendered on a real node: zod strips unknown
// keys, so the lowercase payload parsed cleanly to a null field.
export const initContainerSchema = z.object({
  name: z.string(),
  image: z.string(),
  command: z.array(z.string()).nullish(),
  args: z.array(z.string()).nullish(),
  // Nanoseconds, because Go marshals a time.Duration as its integer count.
  // Zero (or absent) is no timeout, never "immediate" (R11's rule).
  timeout: z.number().optional(),
  pull_policy: z.string().optional(),
})

export const serviceSchema = z.object({
  Project: z.string(),
  Service: z.string(),
  Count: z.number(),
  Image: z.string(),
  // The entrypoint overrides (R12): Command replaces the image's whole argv
  // and rides PascalCase (Desired's field is untagged); args (v1.97) keeps
  // the entrypoint and replaces its arguments, and carries a lowercase json
  // tag like every post-v1.84 field. Both absent on most records.
  Command: z.array(z.string()).nullish(),
  args: z.array(z.string()).nullish(),
  Resources: resourcesSchema,
  Expose: exposeSchema.nullish(),
  // The routes after the first (v1.50). `Expose` stays the primary one so
  // every pre-v1.50 record and single-route reader keeps meaning what it
  // meant; the rest ride here, additively.
  extra_exposes: z.array(exposeSchema).nullish(),
  Publish: z.array(publishSchema).nullish(),
  DependsOn: z.array(z.string()).nullish(),
  Scaling: scalingPolicySchema.nullish(),
  // v1.84: init containers (R32) and where images may come from (R33). Both
  // absent on every record written before the fields existed, and pull_policy
  // is empty whenever the node's own default applies - which is not a value to
  // render as "none".
  init: z.array(initContainerSchema).nullish(),
  pull_policy: z.string().optional(),
  // v1.39: a service lowered from a `function` block. The marker is what the
  // Functions page filters on and the Services page filters out: one record,
  // shown on exactly one page. Both fields carry lowercase json tags.
  runtime: z.string().optional(),
  function: z.unknown().nullish(),
  // v1.64: the desired record's hash, computed at projection time. Compared
  // against alloc spec_hash to see a deploy in flight. Optional: an older
  // daemon simply never shows rollout progress.
  spec_hash: z.string().optional(),
})

export type InitContainer = z.infer<typeof initContainerSchema>

export const servicesResponseSchema = z.object({
  services: z.array(serviceSchema).nullish(),
})

// AllocRecord marshals with lowercase json tags (internal/reconciler/types.go),
// unlike Desired whose untagged fields ride as PascalCase. The distinction is
// the Go structs', not ours: match it field for field.
export const allocSchema = z.object({
  id: z.string(),
  project: z.string(),
  service: z.string(),
  index: z.number(),
  state: z.string(),
  image: z.string().optional(),
  restarts: z.number().optional(),
  last_exit_code: z.number().optional(),
  last_exit_at: z.string().optional(),
  // Why the alloc last stopped, or why it never started (PRD v1.68). Absent on
  // records written before the field existed, and on an alloc that has simply
  // never terminated.
  last_exit_reason: z.string().optional(),
  last_exit_message: z.string().optional(),
  healthy: z.boolean().optional(),
  health_message: z.string().optional(),
  last_probe_at: z.string().optional(),
  created_at: z.string().optional(),
  updated_at: z.string().optional(),
  // The hash of the spec this alloc was created from (empty on adopted
  // records). The planner's staleness rule reads it; so does lib/rollout.
  spec_hash: z.string().optional(),
  // Which init step an alloc in the `init` state is on (R32). init_step is a
  // zero-based ordinal, so it is absent when the alloc is on the first step:
  // read it as 0, never as "missing".
  init_step: z.number().optional(),
  init_name: z.string().optional(),
  init_started_at: z.string().optional(),
})

export const allocsResponseSchema = z.object({
  allocs: z.array(allocSchema).nullish(),
})

export const logLineSchema = z.object({
  alloc_id: z.string(),
  line: z.string(),
})

/**
 * logBatchSchema is one poll tick's log lines (PRD v1.70).
 *
 * The daemon sends a frame per tick, not per line: per line, a 200-line tail
 * overran its send buffer and cost the whole multiplexed socket.
 *
 * `lines` is nullable because Go marshals a nil slice as null, and a schema
 * that only tolerates [] is one refactor from silently discarding every frame,
 * but it is *required*, unlike the other list schemas, because the field
 * carries no omitempty and is therefore always on the wire. Optional would let
 * the pre-v1.70 single-line frame parse as an empty batch and be discarded in
 * silence, which is the one failure a tab open across an upgrade can hit.
 * `dropped` is what this subscription will never deliver, absent rather than
 * zero on the ordinary frame.
 */
export const logBatchSchema = z.object({
  lines: z.array(logLineSchema).nullable(),
  dropped: z.number().optional(),
})

// Functions (v1.39, GET /v1/functions): wasm functions with their triggers,
// derived status and the invoker's counters.
export const eventTriggerSchema = z.object({
  on: z.array(z.string()),
  path: z.string().optional(),
})

export const cronTriggerSchema = z.object({
  schedule: z.string(),
  path: z.string().optional(),
})

export const invokerStatsSchema = z.object({
  invocations: z.number(),
  failures: z.number(),
  last_invoked: z.string().optional(),
  latencies_ms: z.array(z.number()).nullish(),
})

export const functionViewSchema = z.object({
  project: z.string(),
  service: z.string(),
  module: z.string(),
  run_module: z.string().optional(),
  count: z.number(),
  runtime: z.string(),
  memory_bytes: z.number(),
  http: z.boolean().optional(),
  domains: z.array(z.string()).nullish(),
  events: z.array(eventTriggerSchema).nullish(),
  crons: z.array(cronTriggerSchema).nullish(),
  status: z.string(),
  running: z.number(),
  healthy: z.number(),
  restarts: z.number(),
  // Absent means "not measured", never zero; the datapath is not scraped
  // until kanead's first interval, and never in netns mode. A dash is the
  // honest render.
  invocations_per_minute: z.number().optional(),
  invoker: invokerStatsSchema.nullish(),
})

export const functionsResponseSchema = z.object({
  functions: z.array(functionViewSchema).nullish(),
  invoker_dropped: z.number().optional(),
})

export type FunctionView = z.infer<typeof functionViewSchema>
export type FunctionsResponse = z.infer<typeof functionsResponseSchema>

export async function fetchFunctions(signal?: AbortSignal): Promise<FunctionsResponse> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/functions', init)
  if (!resp.ok) throw new Error(`functions: ${resp.status}`)
  return functionsResponseSchema.parse(await resp.json())
}

/**
 * What sign-in methods the daemon offers.
 *
 * It rides on health because that is the one route reachable without a
 * credential (PRD §5.2.1), and the login screen needs the answer before it has
 * one to ask with.
 */
export const oidcStatusSchema = z.object({
  enabled: z.boolean(),
  issuer: z.string().optional(),
  start_path: z.string().optional(),
})

export const healthSchema = z.object({
  status: z.string(),
  // Optional since v1.103: an unauthenticated caller gets status and oidc
  // only (the login screen asks before it holds a credential), and even an
  // identified caller omits ws_connections when the count is zero.
  version: z.string().optional(),
  ws_connections: z.number().optional(),
  oidc: oidcStatusSchema.nullish(),
  // The daemon also sends `pid` and `store_index`. Neither is declared, because
  // nothing here renders either one and zod drops what it is not told about: a
  // required field the dashboard does not read is a validation failure waiting
  // to happen over a number nobody would have missed.
  //
  // Optional so the dashboard also renders against a pre-v1.38 daemon, which
  // simply has no uptime to report.
  started_at: z.string().optional(),
  uptime_seconds: z.number().optional(),
})

export type Service = z.infer<typeof serviceSchema>
export type Alloc = z.infer<typeof allocSchema>
export type LogLine = z.infer<typeof logLineSchema>
export type LogBatch = z.infer<typeof logBatchSchema>
export type Health = z.infer<typeof healthSchema>
export type OIDCStatus = z.infer<typeof oidcStatusSchema>

/**
 * Live resource and traffic samples for one service (PRD §9.1, §12.2).
 *
 * Every value is optional on purpose: the daemon omits a metric it has nothing
 * recent for, and a chart draws that as a gap. "No data" and "no load" are
 * different facts, and drawing them alike says a stopped scraper is an idle
 * service.
 */
export const allocStatsSchema = z.object({
  alloc_id: z.string(),
  cpu: z.number().optional(),
  memory: z.number().optional(),
  memory_bytes: z.number().optional(),
})

/**
 * The edge's labelled totals (PRD §9.1.1).
 *
 * Cumulative counters for the life of the edge process, not a rate. Absent
 * entirely when the edge has not been scraped or the service is not exposed:
 * which is a different fact from a service that has served nothing, and the
 * UI has to render the two differently.
 */
export const edgeBreakdownSchema = z.object({
  codes: z.record(z.string(), z.number()).nullish(),
  request_bytes: z.number(),
  response_bytes: z.number(),
})

export const statsSampleSchema = z.object({
  service: z.string(),
  at: z.string(),
  cpu: z.number().optional(),
  memory: z.number().optional(),
  rps: z.number().optional(),
  p95_latency_ms: z.number().optional(),
  allocs: z.array(allocStatsSchema).nullish(),
  edge: edgeBreakdownSchema.optional(),
  // The seed, on the first frame of a subscription that asked for one and no
  // frame after it (v1.79). A client merges it under its live samples rather
  // than replacing state per frame, which is what keeps a later frame a
  // superset of the one it supersedes.
  history: z.lazy(() => statsHistorySchema).optional(),
  // The seed was refused by the session's budget rather than being empty. A
  // chart that starts blank should be able to say why.
  history_omitted: z.boolean().optional(),
})

export type StatsSample = z.infer<typeof statsSampleSchema>
export type AllocStats = z.infer<typeof allocStatsSchema>
export type EdgeBreakdown = z.infer<typeof edgeBreakdownSchema>

/** Topics the live socket carries (PRD §12.1). */
export const Topic = {
  Services: 'services',
  Allocs: 'allocs',
  Logs: 'logs',
  Stats: 'stats',
  /** The node's own summary and machine stats (v1.79), pushed on the scrape
   * interval so the Overview stops polling REST beside this socket. */
  Node: 'node',
} as const

export type TopicName = (typeof Topic)[keyof typeof Topic]

export const serverFrameSchema = z.object({
  type: z.enum(['data', 'error', 'pong']),
  topic: z.string().optional(),
  key: z.string().optional(),
  data: z.unknown().optional(),
  error: z.string().optional(),
})

export type ServerFrame = z.infer<typeof serverFrameSchema>

export interface SubscribeRequest {
  topic: TopicName
  project?: string
  service?: string
  tail?: number
  /**
   * Follow an init container's log instead of the task's (R32), by its block
   * name. Unlike `tail` this IS part of the subscription key server-side: it
   * selects a different stream rather than more of the same one.
   */
  container?: string
  /**
   * Ask the stats or node topic to seed this subscription's first frame with
   * its recent history (v1.79), so a chart draws its shape before a second
   * sample exists. Opt-in: a page of per-row subscriptions asks for a narrow
   * window, or for nothing at all.
   *
   * None of these are part of the subscription key, deliberately, exactly as
   * `tail` is not: the seed is purely additive, and keying on it would make an
   * ordinary remount open a second live feed.
   */
  history?: boolean
  history_window?: string
  history_series?: string[]
  history_allocs?: boolean
}

/**
 * The subscription key the daemon echoes back, so frames can be routed.
 *
 * Must compose exactly as the daemon's subscriptionKey (internal/api/ws.go,
 * pinned there by TestASubscriptionKeyDistinguishesContainers): container is
 * part of the key when set - it selects a different stream - and absent
 * otherwise, so pre-init subscriptions keep the key they always had. Omitting
 * it here made every init log frame arrive under a key no listener matched.
 */
export function subscriptionKey(req: SubscribeRequest): string {
  if (!req.project && !req.service) return req.topic
  const key = `${req.topic}:${req.project ?? ''}/${req.service ?? ''}`
  return req.container ? `${key}:${req.container}` : key
}

/** Fetch the daemon's health over REST. */
export async function fetchHealth(signal?: AbortSignal): Promise<Health> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/healthz', init)
  if (!resp.ok) throw new Error(`health: ${resp.status}`)
  return healthSchema.parse(await resp.json())
}

/**
 * A pipeline run (PRD §10.2).
 *
 * Every optional field really is optional on the wire: a queued run has no
 * commit, a failed one has no image, and a step that is still going has no
 * finish time. Making them required would have the dashboard reject the exact
 * records an operator most wants to look at.
 */
export const runStepSchema = z.object({
  name: z.string(),
  state: z.string(),
  started_at: z.string(),
  finished_at: z.string().optional(),
  error: z.string().optional(),
})

export const runSchema = z.object({
  id: z.string(),
  project: z.string(),
  service: z.string(),
  state: z.string(),
  trigger: z.string(),
  triggered_by: z.string().optional(),
  commit: z.string().optional(),
  ref: z.string().optional(),
  image: z.string().optional(),
  digest: z.string().optional(),
  steps: z.array(runStepSchema).optional(),
  started_at: z.string(),
  finished_at: z.string().optional(),
  error: z.string().optional(),
})

export const runsResponseSchema = z.object({
  runs: z.array(runSchema),
})

export type Run = z.infer<typeof runSchema>
export type RunStep = z.infer<typeof runStepSchema>

/** Terminal run states: the ones that will not change again. */
const terminalRunStates = new Set(['succeeded', 'failed', 'cancelled'])

export function isRunFinished(run: Run): boolean {
  return terminalRunStates.has(run.state)
}

/** List pipeline runs, newest first. */
export async function fetchRuns(
  opts: { project?: string; service?: string; limit?: number } = {},
  signal?: AbortSignal,
): Promise<Run[]> {
  const query = new URLSearchParams()
  if (opts.project) query.set('project', opts.project)
  if (opts.service) query.set('service', opts.service)
  if (opts.limit) query.set('limit', String(opts.limit))

  const suffix = query.toString() ? `?${query}` : ''
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(`/v1/pipelines${suffix}`, init)
  // 503 is "this daemon has no builder", which is a normal configuration and
  // not an error worth a red banner. It reads as an empty list.
  if (resp.status === 503) return []
  if (!resp.ok) throw new Error(`pipelines: ${resp.status}`)
  return runsResponseSchema.parse(await resp.json()).runs
}

/** Fetch one run. */
export async function fetchRun(
  project: string,
  service: string,
  id: string,
  signal?: AbortSignal,
): Promise<Run> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(`/v1/pipelines/${enc(project)}/${enc(service)}/${enc(id)}`, init)
  if (!resp.ok) throw new Error(`run: ${resp.status}`)
  return runSchema.parse(await resp.json())
}

/**
 * Fetch a run's build log as text.
 *
 * Polled rather than streamed, unlike workload logs. A build log is at most a
 * few hundred kilobytes and finishes on its own, so re-reading it costs less
 * than a second websocket topic that would exist for one page.
 */
export async function fetchRunLog(
  project: string,
  service: string,
  id: string,
  signal?: AbortSignal,
): Promise<string> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(
    `/v1/pipelines/${enc(project)}/${enc(service)}/${enc(id)}/logs`,
    init,
  )
  // A queued run has no log file yet, which is not a failure.
  if (resp.status === 404) return ''
  if (!resp.ok) throw new Error(`build log: ${resp.status}`)
  return await resp.text()
}

/** Queue a build. */
export async function triggerBuild(
  project: string,
  service: string,
  deploy: boolean,
  csrf?: string,
): Promise<Run> {
  const resp = await apiFetch(`/v1/pipelines/${enc(project)}/${enc(service)}/build`, {
    method: 'POST',
    body: { deploy },
    ...(csrf ? { csrf } : {}),
  })
  return runSchema.parse(await resp.json())
}

// ---- service lifecycle (PRD §5.2.1, v1.26) ----

/**
 * scaleService writes one number; the reconciler converges.
 *
 * Stop is a scale to zero and start is a scale back up: the same route the
 * autoscaler and `kanea scale` use, so there is no second path to the runtime
 * for the dashboard to disagree with.
 */
export async function scaleService(
  project: string,
  service: string,
  count: number,
  csrf?: string,
): Promise<void> {
  await apiFetch(`/v1/services/${enc(project)}/${enc(service)}/scale`, {
    method: 'POST',
    body: { count },
    ...(csrf ? { csrf } : {}),
  })
}

/** restartService bumps the restart generation: a rolling restart through the
 * same update policy a deploy uses. */
export async function restartService(project: string, service: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/services/${enc(project)}/${enc(service)}/restart`, {
    method: 'POST',
    ...(csrf ? { csrf } : {}),
  })
}

/**
 * deleteService removes one service declaration (PRD v1.100): the same DELETE
 * route `kanea remove` and MCP's delete_service use. Containers, alloc
 * records, VIP, routes and mounts go; volume data is kept (v1.83), so
 * re-applying the spec brings the service back with its data.
 */
export async function deleteService(project: string, service: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/services/${enc(project)}/${enc(service)}`, {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
}

/** Sync a project's git source. */
export async function syncProject(project: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/projects/${enc(project)}/sync`, {
    method: 'POST',
    ...(csrf ? { csrf } : {}),
  })
}

/**
 * deleteProject removes a whole project (PRD v1.104): every service
 * declaration and the project's pipeline/notification config, in one batch on
 * the daemon. Volume data, secrets and log files survive; a git-backed
 * project stops syncing, because the record that drives the poll loop goes.
 */
export async function deleteProject(project: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/projects/${enc(project)}`, {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
}

/** applyServices is PUT /v1/services: full Desired records in, additively
 * applied. The records are opaque here on purpose - see stopProject. */
export async function applyServices(services: unknown[], csrf?: string): Promise<void> {
  await apiFetch('/v1/services', {
    method: 'PUT',
    body: { services },
    ...(csrf ? { csrf } : {}),
  })
}

/**
 * stopProject stops every service in a project: the CLI's own recipe (a fresh
 * read of each full record, count zero, one atomic apply), not a per-service
 * scale - the scale route refuses zero for an autoscaled service with a
 * min above it, and the apply path is how `kanea stop` has always spelled it.
 *
 * Two traps make the records deliberately opaque `unknown`s. The read must be
 * this HTTP GET, never the websocket topic: the live feed elides config-file
 * contents, and a PUT built from it would apply every file back empty. And
 * the records must not go through a zod object schema: parsing strips unknown
 * keys, which is the same elision in client form. Only Project/Service/Count
 * are looked at; everything else rides through byte-for-byte.
 */
export async function stopProject(project: string, csrf?: string): Promise<void> {
  const resp = await apiFetch('/v1/services')
  const body = (await resp.json()) as { services?: Record<string, unknown>[] | null }
  const mine = (body.services ?? []).filter((s) => s['Project'] === project)
  if (mine.length === 0) return
  await applyServices(
    mine.map((s) => ({ ...s, Count: 0 })),
    csrf,
  )
}

/** enc escapes one path segment. Names are DNS-1123, but URLs are URLs. */
function enc(segment: string): string {
  return encodeURIComponent(segment)
}

// ---- events (PRD §11, §12) ----

export const eventSchema = z.object({
  id: z.string(),
  name: z.string(),
  // Severity arrives as a name; the Go side marshals it that way so a feed is
  // readable without a lookup table.
  severity: z.enum(['info', 'warning', 'error']).catch('warning'),
  project: z.string().optional(),
  service: z.string().optional(),
  message: z.string(),
  detail: z.string().optional(),
  at: z.string(),
})

export const eventsResponseSchema = z.object({
  events: z.array(eventSchema).default([]),
  // How many events the dispatcher could not queue. Surfaced rather than
  // hidden: a feed that is quiet because everything is fine and one that is
  // quiet because the queue overflowed look identical otherwise.
  dropped: z.number().optional(),
})

export type KaneaEvent = z.infer<typeof eventSchema>
export type EventsResponse = z.infer<typeof eventsResponseSchema>

/** Read the notification feed, newest first. */
export async function fetchEvents(
  opts: { project?: string; limit?: number } = {},
  signal?: AbortSignal,
): Promise<EventsResponse> {
  const query = new URLSearchParams()
  if (opts.project) query.set('project', opts.project)
  if (opts.limit) query.set('limit', String(opts.limit))

  const suffix = query.toString() ? `?${query}` : ''
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(`/v1/events${suffix}`, init)
  if (!resp.ok) throw new Error(`events: ${resp.status}`)
  return eventsResponseSchema.parse(await resp.json())
}

// ---- node stats (PRD §17) ----

/**
 * The machine's own numbers. Every metric is optional because the reader
 * reports nothing rather than a made-up figure: the first CPU read has no
 * delta to compute from, and procfs may be unreadable entirely.
 */
/** One visible GPU (v1.42). VRAM fields are absent when a driver could not
 * report them: an [N/A] from nvidia-smi is not an empty card. */
export const nodeGPUSchema = z.object({
  name: z.string(),
  // How busy the card is (v1.94). Absent for a driver that publishes no busy
  // counter, which is every integrated Intel GPU: absent, never zero.
  util_percent: z.number().optional(),
  vram_used_bytes: z.number().optional(),
  vram_total_bytes: z.number().optional(),
  vram_percent: z.number().optional(),
})

export const nodeMachineSchema = z.object({
  cpu_percent: z.number().optional(),
  load1: z.number().optional(),
  load5: z.number().optional(),
  load15: z.number().optional(),
  memory_total_bytes: z.number().optional(),
  memory_available_bytes: z.number().optional(),
  memory_percent: z.number().optional(),
  gpus: z.array(nodeGPUSchema).optional(),
  gpu_util_percent: z.number().optional(),
  gpu_vram_percent: z.number().optional(),
  cores: z.number(),
  at: z.string(),
})

export const nodeStatsSchema = z.object({
  version: z.string(),
  projects: z.number(),
  services: z.number(),
  allocs: z.number(),
  running: z.number(),
  unhealthy: z.number(),
  failed: z.number(),
  metrics: z.object({ series: z.number(), dropped: z.number() }).nullish(),
  breaker_open: z.boolean(),
  events_dropped: z.number().optional(),
  node: nodeMachineSchema.nullish(),
  at: z.string(),
})

export type NodeStats = z.infer<typeof nodeStatsSchema>

/**
 * What the `node` topic pushes (v1.79): the same body GET /v1/stats serves,
 * plus the seed on the first frame. Extended from the REST schema rather than
 * restated, because the daemon embeds it for exactly that reason.
 */
export const nodeSampleSchema = nodeStatsSchema.extend({
  history: z.lazy(() => statsHistorySchema).optional(),
  history_omitted: z.boolean().optional(),
})

export type NodeSample = z.infer<typeof nodeSampleSchema>

/** Fetch the node summary: declared counts, alloc states, machine stats. */
export async function fetchNodeStats(signal?: AbortSignal): Promise<NodeStats> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/stats', init)
  if (!resp.ok) throw new Error(`stats: ${resp.status}`)
  return nodeStatsSchema.parse(await resp.json())
}

// ---- stats history (PRD §9.1, v1.38) ----

export const historyPointSchema = z.object({
  at: z.string(),
  value: z.number(),
})

/** One window of sparse series at one resolution. */
export const historyBlockSchema = z.object({
  from: z.string(),
  to: z.string(),
  interval_seconds: z.number(),
  // Sparse: a gap is an absent point, never a zero. The interval is what lets
  // the client rebuild fixed slots and put the gaps back.
  series: z.record(z.string(), z.array(historyPointSchema).nullable()),
})

export type HistoryBlock = z.infer<typeof historyBlockSchema>

/**
 * The seed a stats or node subscription carries on its first frame (v1.79),
 * and the body GET /v1/stats/history serves.
 *
 * `allocs` is the per-alloc breakdown over its own shorter window: a sparkline
 * in a table cell is sixty pixels wide, so it is not seeded with the chart's
 * window. It arrives whole or not at all, and `allocs_omitted` says which:
 * truncating it to a second window would leave the client rebuilding slots
 * against the wrong interval, which draws a wrong chart rather than no chart.
 */
export const statsHistorySchema = historyBlockSchema.extend({
  subject: z.string().optional(),
  allocs: z.record(z.string(), historyBlockSchema).nullish(),
  allocs_omitted: z.boolean().optional(),
})

export type StatsHistory = z.infer<typeof statsHistorySchema>

/**
 * Fetch a metric history for seeding sparklines. Returns null when the daemon
 * predates the route or has no metrics store: the charts then simply start
 * empty and accumulate live, exactly as they did before v1.38.
 */
export async function fetchStatsHistory(
  target: { project: string; service: string; allocs?: boolean } | 'node',
  signal?: AbortSignal,
): Promise<StatsHistory | null> {
  const suffix =
    target === 'node'
      ? ''
      : `?project=${enc(target.project)}&service=${enc(target.service)}` +
        (target.allocs ? '&allocs=true' : '')
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(`/v1/stats/history${suffix}`, init)
  if (resp.status === 404 || resp.status === 503) return null
  if (!resp.ok) throw new Error(`history: ${resp.status}`)
  return statsHistorySchema.parse(await resp.json())
}

// ---- projects (PRD §12.2) ----

export const projectGitSchema = z.object({
  url: z.string(),
  branch: z.string().optional(),
  path: z.string().optional(),
  last_commit: z.string().optional(),
  last_sync_at: z.string().optional(),
})

export const projectSummarySchema = z.object({
  name: z.string(),
  services: z.number(),
  allocs: z.number(),
  running: z.number(),
  git: projectGitSchema.nullish(),
  // Channel names only, never tokens, which is also all the routing hint on
  // the Events page needs.
  notifications: z.array(z.string()).nullish(),
})

export const projectsResponseSchema = z.object({
  projects: z.array(projectSummarySchema).nullish(),
})

export type ProjectSummary = z.infer<typeof projectSummarySchema>

/** List projects with their git and notification facts. */
export async function fetchProjects(signal?: AbortSignal): Promise<ProjectSummary[]> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/projects', init)
  if (!resp.ok) throw new Error(`projects: ${resp.status}`)
  return projectsResponseSchema.parse(await resp.json()).projects ?? []
}

// ---- volumes (PRD §8, §12.2, v1.69) ----

/**
 * One service's use of a storage resource.
 *
 * `used_bytes` and `size_bytes` are optional on the wire and stay optional
 * here, deliberately: an unmeasured volume has no reading, and a default of 0
 * would say it is empty (§9.2, "no data" is never zero). Every renderer of
 * these two fields must distinguish `undefined` from `0`.
 */
export const volumeMountSchema = z.object({
  project: z.string(),
  service: z.string(),
  volume: z.string(),
  mount_path: z.string().optional(),
  read_only: z.boolean().optional(),
  path: z.string().optional(),
  used_bytes: z.number().optional(),
  size_bytes: z.number().optional(),
  // ok | over | unmeasured, as internal/api/volumes.go names them.
  state: z.string(),
})

export const volumeStorageSchema = z.object({
  project: z.string(),
  name: z.string(),
  type: z.string(),
  target: z.string().optional(),
  mounts: z.array(volumeMountSchema).nullish(),
})

export const volumesResponseSchema = z.object({
  storages: z.array(volumeStorageSchema).nullish(),
})

export type VolumeMount = z.infer<typeof volumeMountSchema>
export type VolumeStorage = z.infer<typeof volumeStorageSchema>

/** List storage resources with everything mounting them. */
export async function fetchVolumes(signal?: AbortSignal): Promise<VolumeStorage[]> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/volumes', init)
  if (!resp.ok) throw new Error(`volumes: ${resp.status}`)
  return volumesResponseSchema.parse(await resp.json()).storages ?? []
}

// ---- audit log (PRD §13.3, §14 A09) ----

export const auditEntrySchema = z.object({
  id: z.string(),
  time: z.string(),
  actor: z.string().optional(),
  role: z.string().optional(),
  via: z.string().optional(),
  action: z.string(),
  target: z.string().optional(),
  result: z.string(),
  status: z.number().optional(),
  source: z.string().optional(),
  detail: z.string().optional(),
})

export const auditResponseSchema = z.object({
  entries: z.array(auditEntrySchema).nullish(),
  next_after: z.string().optional(),
  more: z.boolean().optional(),
})

export type AuditEntry = z.infer<typeof auditEntrySchema>

/** Read the audit log, newest first. Admin-only at the daemon. */
export async function fetchAudit(limit: number, signal?: AbortSignal): Promise<AuditEntry[]> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch(`/v1/audit?limit=${limit}`, init)
  if (!resp.ok) throw new Error(`audit: ${resp.status}`)
  return auditResponseSchema.parse(await resp.json()).entries ?? []
}

// ---- backups (PRD §15.3) ----

export const backupPartSchema = z.object({
  name: z.string(),
  size: z.number(),
  sha256: z.string(),
})

export const backupSchema = z.object({
  id: z.string(),
  key_id: z.string().optional(),
  created_at: z.string(),
  index: z.number(),
  reason: z.string().optional(),
  node: z.string().optional(),
  version: z.string().optional(),
  snapshot: backupPartSchema,
  counts: z.record(z.string(), z.number()).optional(),
})

export const replicationStatusSchema = z.object({
  sink: z.string().default(''),
  shipped_to: z.number().default(0),
  last_segment_at: z.string().optional(),
  last_snapshot_at: z.string().optional(),
  failures: z.number().default(0),
})

export const backupsResponseSchema = z.object({
  backups: z.array(backupSchema).default([]),
  replication: replicationStatusSchema.default({
    sink: '',
    shipped_to: 0,
    failures: 0,
  }),
})

export type Backup = z.infer<typeof backupSchema>
export type ReplicationStatus = z.infer<typeof replicationStatusSchema>
export type BackupsResponse = z.infer<typeof backupsResponseSchema>

/**
 * List archives and report replication health.
 *
 * A 503 means no backup destination is configured, which is a supported (if
 * regrettable) state rather than a failure. The page says so explicitly: an
 * empty list with no explanation reads as "backups are fine and there are none
 * yet", which is the opposite of the truth.
 */
export async function fetchBackups(signal?: AbortSignal): Promise<BackupsResponse | null> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/backups', init)
  if (resp.status === 503) return null
  if (!resp.ok) throw new Error(`backups: ${resp.status}`)
  return backupsResponseSchema.parse(await resp.json())
}

/** Take an on-demand archive. */
export async function createBackup(reason: string, csrf?: string): Promise<void> {
  await apiFetch('/v1/backups', {
    method: 'POST',
    body: { reason },
    ...(csrf ? { csrf } : {}),
  })
}

/** Check an archive against its manifest. A read, so no CSRF: the daemon
 * only checks the token on mutations. */
export async function verifyBackup(id: string): Promise<void> {
  await apiFetch(`/v1/backups/${enc(id)}/verify`)
}

export const stageRestoreResponseSchema = z.object({
  staged: z.boolean(),
  message: z.string().optional(),
  at: z.string().optional(),
})

export type StageRestoreResponse = z.infer<typeof stageRestoreResponseSchema>

/**
 * Stage a restore for the next daemon start (PRD §15.3).
 *
 * Staged, never performed in place: the API has no route that restores a
 * running node, by design. This writes the request; the daemon acts on it at
 * its next start, before anything opens the Store.
 */
export async function stageRestore(id: string, csrf?: string): Promise<StageRestoreResponse> {
  const resp = await apiFetch(`/v1/backups/restore`, {
    method: 'POST',
    body: { archive: id },
    ...(csrf ? { csrf } : {}),
  })
  return stageRestoreResponseSchema.parse(await resp.json())
}

// ---- upgrade (PRD v1.107, §15.4) ----

/** Running vs latest release, from the daemon's ~1h cache. */
export const upgradeCheckSchema = z.object({
  running: z.string(),
  latest: z.string(),
  update_available: z.boolean(),
  // When the daemon last asked the release host, which the cache can put
  // well before "now": shown so a reader knows how stale "latest" may be.
  checked_at: z.string().optional(),
})

export type UpgradeCheck = z.infer<typeof upgradeCheckSchema>

export const upgradeResponseSchema = z.object({
  installed: z.string(),
  restarting: z.boolean(),
  // The unsupervised case: installed, but the restart is the operator's.
  restart_required: z.boolean().optional(),
  notes: z.array(z.string()),
})

export type UpgradeResponse = z.infer<typeof upgradeResponseSchema>

/**
 * Ask the daemon whether a newer release exists. Admin-only, and the check
 * runs only while a dashboard asks (PRD v1.107): the daemon caches the answer
 * for an hour, so the refetch cadence here costs the release host at most one
 * request an hour. 503 means this daemon cannot upgrade itself (no upgrader
 * wired: a dev run, a non-Linux build), which hides the control rather than
 * erroring: null.
 */
export async function fetchUpgradeCheck(signal?: AbortSignal): Promise<UpgradeCheck | null> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/upgrade', init)
  if (resp.status === 503) return null
  if (!resp.ok) throw new Error(`upgrade check: ${resp.status}`)
  return upgradeCheckSchema.parse(await resp.json())
}

/**
 * Install a release over the running binary (PRD v1.107): the daemon runs
 * `kanea upgrade`'s own fetch-verify-install, takes the pre-upgrade backup,
 * answers, and then restarts the edge and itself. When the response says
 * `restarting`, poll health until the new version answers and reload the
 * page: the reload is what swaps in the new embedded dashboard.
 */
export async function runUpgrade(version?: string, csrf?: string): Promise<UpgradeResponse> {
  const resp = await apiFetch('/v1/upgrade', {
    method: 'POST',
    ...(version ? { body: { version } } : {}),
    ...(csrf ? { csrf } : {}),
  })
  return upgradeResponseSchema.parse(await resp.json())
}

// ---- host updates (PRD v1.108) ----

export const packageUpdateSchema = z.object({
  name: z.string(),
  // Absent for a package the upgrade newly pulls in.
  installed: z.string().optional(),
  candidate: z.string(),
  origin: z.string().optional(),
  security: z.boolean().optional(),
})

export type PackageUpdate = z.infer<typeof packageUpdateSchema>

/**
 * The host's update state. Absence is unknown, never zero (§9.2): an
 * unsupported package manager sends no totals, and the page must render
 * unknown for them rather than a reassuring 0.
 */
export const updatesViewSchema = z.object({
  os: z.object({
    name: z.string().optional(),
    kernel: z.string().optional(),
    package_manager: z.string().optional(),
    pending: z.array(packageUpdateSchema).optional(),
    pending_total: z.number().optional(),
    security_total: z.number().optional(),
    lists_refreshed_at: z.string().optional(),
    reboot_required: z.boolean().optional(),
  }),
  components: z
    .array(z.object({ name: z.string(), pinned: z.string(), installed: z.string().optional() }))
    .optional(),
  checked_at: z.string().optional(),
})

export type UpdatesView = z.infer<typeof updatesViewSchema>

/**
 * The node's OS and component update state (PRD v1.108). Admin-only; the
 * daemon reads local state only and caches briefly, so the refetch cadence
 * here bounds how often it execs the package manager. 503 means this daemon
 * does not inspect its host (a dev run): null, hiding the cards.
 */
export async function fetchUpdates(signal?: AbortSignal): Promise<UpdatesView | null> {
  const init: RequestInit = signal ? { signal } : {}
  const resp = await fetch('/v1/updates', init)
  if (resp.status === 503) return null
  if (!resp.ok) throw new Error(`updates: ${resp.status}`)
  return updatesViewSchema.parse(await resp.json())
}

// ---- node settings (PRD v1.46, §15.1) ----

/**
 * The notifications channel block serialises with Go field names: the
 * jobspec.Notifications type carries no json tags, so `Telegram`, `On` and the
 * rest arrive PascalCase; the same fact the service schema notes about
 * `Desired`. `DefRange` also rides along and is deliberately not declared
 * here: zod strips unknown keys, and a PUT never needs to send it.
 */
export const telegramChannelSchema = z.object({
  ChatID: z.string().optional(),
  TokenRef: z.string().optional(),
})

export const webhookChannelSchema = z.object({
  URL: z.string().optional(),
  SecretRef: z.string().optional(),
})

export const slackChannelSchema = z.object({
  URLRef: z.string().optional(),
})

export const ntfyChannelSchema = z.object({
  URL: z.string().optional(),
  TokenRef: z.string().optional(),
})

export const smtpChannelSchema = z.object({
  Host: z.string().optional(),
  Port: z.string().optional(),
  From: z.string().optional(),
  To: z.array(z.string()).nullish(),
  Username: z.string().optional(),
  PasswordRef: z.string().optional(),
})

export const notificationsSchema = z.object({
  Telegram: telegramChannelSchema.nullish(),
  Webhook: webhookChannelSchema.nullish(),
  Slack: slackChannelSchema.nullish(),
  Ntfy: ntfyChannelSchema.nullish(),
  SMTP: smtpChannelSchema.nullish(),
  On: z.array(z.string()).nullish(),
  Severity: z.string().optional(),
})

export type WireNotifications = z.infer<typeof notificationsSchema>

export const s3DestinationSchema = z.object({
  url: z.string(),
  endpoint: z.string(),
  region: z.string().optional(),
  access_key: z.string().optional(),
  // A `secret:` reference, never the key itself. The daemon refuses anything
  // else by shape, and the form's helper text says the same thing earlier.
  secret_key_ref: z.string().optional(),
  path_style: z.boolean().nullish(),
})

export const backupSettingsRecordSchema = z.object({
  dir: z.string().optional(),
  s3: s3DestinationSchema.nullish(),
  // Durations travel as Go duration strings ("6h0m0s"); the form accepts the
  // shorter spellings and the daemon parses them.
  snapshot_interval: z.string().optional(),
  segment_interval: z.string().optional(),
  retention: z.number().optional(),
})

export const backupLiveStatusSchema = z.object({
  sink: z.string(),
  shipped_to: z.number(),
  last_segment_at: z.string().optional(),
  last_snapshot_at: z.string().optional(),
  failures: z.number(),
})

export const backupSettingsViewSchema = z.object({
  // "store", "file" or "none": where the effective configuration came from.
  source: z.string(),
  settings: backupSettingsRecordSchema.nullish(),
  status: backupLiveStatusSchema.nullish(),
})

export const notificationSettingsViewSchema = z.object({
  source: z.string(),
  settings: z.object({ channels: notificationsSchema.nullish() }).nullish(),
})

export const nodeConfigSchema = z.object({
  listen: z.string().optional(),
  tls: z.boolean(),
  base_domain: z.string().optional(),
  // "ebpf" on Linux, "netns" anywhere else: the platform's, not a setting.
  network_mode: z.string(),
  node_cidr: z.string(),
  cluster_cidr: z.string(),
  service_cidr: z.string(),
  node_cidr6: z.string().optional(),
  cluster_cidr6: z.string().optional(),
  service_cidr6: z.string().optional(),
  dns_listen: z.string().optional(),
  data_dir: z.string(),
  log_dir: z.string(),
  publish_ports: z.string().optional(),
  tls_default: z.string().optional(),
  // The `debug { image = "…" }` stanza: the default image of a debug session.
  debug_image: z.string().optional(),
})

export const settingsResponseSchema = z.object({
  node: nodeConfigSchema,
  backup: backupSettingsViewSchema,
  notifications: notificationSettingsViewSchema,
})

export type BackupSettingsRecord = z.infer<typeof backupSettingsRecordSchema>
export type S3Destination = z.infer<typeof s3DestinationSchema>
export type BackupSettingsView = z.infer<typeof backupSettingsViewSchema>
export type NotificationSettingsView = z.infer<typeof notificationSettingsViewSchema>
export type NodeConfig = z.infer<typeof nodeConfigSchema>
export type SettingsResponse = z.infer<typeof settingsResponseSchema>

/** Fetch the whole settings view. Admin-only at the daemon. */
export async function fetchSettings(signal?: AbortSignal): Promise<SettingsResponse> {
  const resp = await apiFetch('/v1/settings', signal ? { signal } : {})
  return settingsResponseSchema.parse(await resp.json())
}

/**
 * Replace the backup destination. A 400 carries the daemon's own refusal
 * (including the probe failure text) and apiFetch surfaces it verbatim, which
 * is what the form's error banner shows.
 */
export async function putBackupSettings(
  rec: BackupSettingsRecord,
  csrf?: string,
): Promise<BackupSettingsView> {
  const resp = await apiFetch('/v1/settings/backup', {
    method: 'PUT',
    body: rec,
    ...(csrf ? { csrf } : {}),
  })
  return backupSettingsViewSchema.parse(await resp.json())
}

/** Delete the backup record, reverting the node to its kanea.hcl. */
export async function resetBackupSettings(csrf?: string): Promise<BackupSettingsView> {
  const resp = await apiFetch('/v1/settings/backup', {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
  return backupSettingsViewSchema.parse(await resp.json())
}

/** Replace the node-level notification channels. */
export async function putNotificationSettings(
  channels: WireNotifications,
  csrf?: string,
): Promise<NotificationSettingsView> {
  const resp = await apiFetch('/v1/settings/notifications', {
    method: 'PUT',
    body: { channels },
    ...(csrf ? { csrf } : {}),
  })
  return notificationSettingsViewSchema.parse(await resp.json())
}

/** Remove the node-level channel record. */
export async function resetNotificationSettings(csrf?: string): Promise<NotificationSettingsView> {
  const resp = await apiFetch('/v1/settings/notifications', {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
  return notificationSettingsViewSchema.parse(await resp.json())
}

export const testResultSchema = z.object({
  channel: z.string(),
  project: z.string().optional(),
  ok: z.boolean(),
  error: z.string().optional(),
})

export const testResultsResponseSchema = z.object({
  results: z.array(testResultSchema).nullish(),
})

export type ChannelTestResult = z.infer<typeof testResultSchema>

/** Send a test message through the node-level channels. Empty tests them all. */
export async function testNodeChannels(
  channel: string,
  csrf?: string,
): Promise<ChannelTestResult[]> {
  const resp = await apiFetch(
    `/v1/settings/notifications/test?channel=${enc(channel)}`,
    { method: 'POST', ...(csrf ? { csrf } : {}) },
  )
  return testResultsResponseSchema.parse(await resp.json()).results ?? []
}

export const projectNotificationsViewSchema = z.object({
  project: z.string(),
  notifications: notificationsSchema.nullish(),
  // The next git sync wins for a synced project: the spec file is the durable
  // home of this block, and the page warns before someone edits into the void.
  git_managed: z.boolean(),
  warning: z.string().optional(),
})

export type ProjectNotificationsView = z.infer<typeof projectNotificationsViewSchema>

/** Read one project's channel config. */
export async function fetchProjectNotifications(
  project: string,
  signal?: AbortSignal,
): Promise<ProjectNotificationsView> {
  const resp = await apiFetch(
    `/v1/projects/${enc(project)}/notifications`,
    signal ? { signal } : {},
  )
  return projectNotificationsViewSchema.parse(await resp.json())
}

/** Replace one project's channel config. Null removes it. */
export async function putProjectNotifications(
  project: string,
  notifications: WireNotifications | null,
  csrf?: string,
): Promise<ProjectNotificationsView> {
  const resp = await apiFetch(`/v1/projects/${enc(project)}/notifications`, {
    method: 'PUT',
    body: { notifications },
    ...(csrf ? { csrf } : {}),
  })
  return projectNotificationsViewSchema.parse(await resp.json())
}

/** Send a test message through one project's channels. */
export async function testProjectChannels(
  project: string,
  channel: string,
  csrf?: string,
): Promise<ChannelTestResult[]> {
  const resp = await apiFetch(
    `/v1/projects/${enc(project)}/notifications/test?channel=${enc(channel)}`,
    { method: 'POST', ...(csrf ? { csrf } : {}) },
  )
  return testResultsResponseSchema.parse(await resp.json()).results ?? []
}

// ---- accounts (PRD §13.2, §13.3) ----

export const userSchema = z.object({
  name: z.string(),
  role: z.enum(['admin', 'viewer']),
  created: z.string(),
  updated: z.string(),
})

export const usersResponseSchema = z.object({
  users: z.array(userSchema).nullish(),
})

export type UserAccount = z.infer<typeof userSchema>

/** List accounts. Hashes are stripped by the store before this. */
export async function fetchUsers(signal?: AbortSignal): Promise<UserAccount[]> {
  const resp = await apiFetch('/v1/users', signal ? { signal } : {})
  return usersResponseSchema.parse(await resp.json()).users ?? []
}

/** Create or replace an account. The daemon answers 204 with no body. */
export async function putUser(
  name: string,
  password: string,
  role: 'admin' | 'viewer',
  csrf?: string,
): Promise<void> {
  await apiFetch(`/v1/users/${enc(name)}`, {
    method: 'PUT',
    body: { password, role },
    ...(csrf ? { csrf } : {}),
  })
}

/** Remove an account. Deleting the last admin is refused with a 409. */
export async function deleteUser(name: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/users/${enc(name)}`, {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
}

/**
 * A bearer token's public half. `expires` and `last_used` arrive as the Go
 * zero time when unset (the struct field cannot omit itself) so the page
 * runs them through isZeroTime before calling anything "never".
 */
export const tokenSchema = z.object({
  id: z.string(),
  name: z.string(),
  role: z.enum(['admin', 'viewer']),
  created: z.string(),
  expires: z.string().optional(),
  last_used: z.string().optional(),
})

export const tokensResponseSchema = z.object({
  tokens: z.array(tokenSchema).nullish(),
})

export const tokenCreatedSchema = z.object({
  token: tokenSchema,
  // The presented form, returned exactly once. Nothing stores it: a lost
  // token is replaced, not recovered.
  secret: z.string(),
})

export type ApiToken = z.infer<typeof tokenSchema>
export type TokenCreated = z.infer<typeof tokenCreatedSchema>

/** List bearer tokens, without their hashes. */
export async function fetchTokens(signal?: AbortSignal): Promise<ApiToken[]> {
  const resp = await apiFetch('/v1/tokens', signal ? { signal } : {})
  return tokensResponseSchema.parse(await resp.json()).tokens ?? []
}

/** Mint a token. The secret in the response is shown once and never again. */
export async function createToken(
  req: { name: string; role: 'admin' | 'viewer'; expires_in?: string },
  csrf?: string,
): Promise<TokenCreated> {
  const body: Record<string, unknown> = { name: req.name, role: req.role }
  if (req.expires_in) body['expires_in'] = req.expires_in
  const resp = await apiFetch('/v1/tokens', {
    method: 'POST',
    body,
    ...(csrf ? { csrf } : {}),
  })
  return tokenCreatedSchema.parse(await resp.json())
}

/** Revoke a token by id. */
export async function revokeToken(id: string, csrf?: string): Promise<void> {
  await apiFetch(`/v1/tokens/${enc(id)}`, {
    method: 'DELETE',
    ...(csrf ? { csrf } : {}),
  })
}

// ---- audit paging (PRD §13.3) ----

export const auditPageSchema = z.object({
  entries: z.array(auditEntrySchema).nullish(),
  next_after: z.string().optional(),
  more: z.boolean().optional(),
})

export type AuditPage = z.infer<typeof auditPageSchema>

/**
 * Read one page of the audit log, newest first, with the daemon's own filters:
 * actor, action and the `after` cursor are all server-side, so the page
 * never downloads the log to search it.
 */
export async function fetchAuditPage(
  opts: { after?: string; actor?: string; action?: string; limit?: number } = {},
  signal?: AbortSignal,
): Promise<AuditPage> {
  const query = new URLSearchParams()
  if (opts.after) query.set('after', opts.after)
  if (opts.actor) query.set('actor', opts.actor)
  if (opts.action) query.set('action', opts.action)
  if (opts.limit) query.set('limit', String(opts.limit))
  const suffix = query.toString() ? `?${query}` : ''
  const resp = await apiFetch(`/v1/audit${suffix}`, signal ? { signal } : {})
  return auditPageSchema.parse(await resp.json())
}

// ---- edge port policy (PRD §6.2 R22) ----

export const edgePolicySchema = z.object({
  publish_enabled: z.boolean(),
  publish_ports: z.string(),
  ranges: z.array(z.object({ from: z.number(), to: z.number() })).nullish(),
  reserved: z.array(z.number()).nullish(),
})

export type EdgePolicy = z.infer<typeof edgePolicySchema>

/** Read which node ports a spec may claim on this node. */
export async function fetchEdgePolicy(signal?: AbortSignal): Promise<EdgePolicy> {
  const resp = await apiFetch('/v1/edge/policy', signal ? { signal } : {})
  return edgePolicySchema.parse(await resp.json())
}

// ---- external secret providers (PRD §5.2.13) ----

export const secretMappingStatusSchema = z.object({
  to: z.string(),
  ref: z.string(),
  last_synced: z.string().optional(),
  error: z.string().optional(),
})

export const secretProviderStatusSchema = z.object({
  kind: z.string(),
  name: z.string(),
  mappings: z.number(),
  last_attempt: z.string().optional(),
  last_success: z.string().optional(),
  entries: z.array(secretMappingStatusSchema).nullish(),
})

export const secretProvidersResponseSchema = z.object({
  providers: z.array(secretProviderStatusSchema).nullish(),
})

export type SecretProviderStatus = z.infer<typeof secretProviderStatusSchema>

/**
 * Read provider sync status: metadata by construction, never values. Null
 * when this node's kanea.hcl has no provider blocks, which is the common case
 * and not worth a section, let alone an error.
 */
export async function fetchSecretProviders(
  signal?: AbortSignal,
): Promise<SecretProviderStatus[] | null> {
  try {
    const resp = await apiFetch('/v1/secrets/providers', signal ? { signal } : {})
    return secretProvidersResponseSchema.parse(await resp.json()).providers ?? []
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) return null
    throw err
  }
}
