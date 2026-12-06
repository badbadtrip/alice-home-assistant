import { CreateApplication, TServiceParams } from '@digital-alchemy/core'
import { LIB_HASS } from '@digital-alchemy/hass'
import {
  Functions,
  FunctionStateServerStateResponse
} from '@v3rt3p/types/function-state-server'
import dotenv from 'dotenv'
import express from 'express'
import { createHash, timingSafeEqual } from 'node:crypto'
import { statSync } from 'node:fs'
import { readFile } from 'node:fs/promises'
import z from 'zod'

import { ActivityEvent, ActivityJournal, ActivityRecord } from './activity'
import { loadConfig } from './config'
import { aliasConflict, deviceVoiceNames, dictionaryReport, localVoicePhrases, resolveLightCommand } from './control'
import { buildDevices, DeviceEntry, snapshotEntity } from './devices'
import { executeFunction } from './execution'
import { createHomeAssistantApi, HomeAssistantApi } from './home-assistant'
import { getLogger } from './logger'
import { MusicSettingsSchema, readMusicSettings, speakerSource, writeMusicSettings } from './music'
import { bridgePhrases, BUILTIN, keptRules, phraseRules, PhrasesSchema, ruleList } from './phrases'
import { previewCommand } from './preview'
import { callReadTool, READ_TOOLS } from './read-tools'
import { readSpeakers, RELAY_PLAYER_SERVICES, RelayPlayerRequestSchema, RelayRequestSchema, relayRooms, relaySpeaker, relayText } from './relay'
import { addSendspinRoutes } from './sendspin'
import { isSpeakerAllowed, speakerDevices } from './speaker-access'

const logger = getLogger()

dotenv.config({
  path: '.env.local'
})
dotenv.config()

const CONFIG_PATH = process.env.CONFIG_PATH ?? 'config.yaml'
const PORT = Number.parseInt(process.env.PORT || '8080')

/**
 * The device list is rebuilt when Home Assistant reports a registry change or the
 * exposure config file changes. The long limit is only a safety net for a lost event.
 */
const DEVICE_CACHE_MS = 10 * 60_000
const REGISTRY_EVENTS = ['entity_registry_updated', 'device_registry_updated', 'area_registry_updated',
  'label_registry_updated', 'floor_registry_updated']

function collectFunctions (devices: Map<string, DeviceEntry>): Functions {
  const result: Functions = {}
  for (const device of devices.values()) {
    for (const function_ of device.functions) {
      result[function_.name] = {
        arguments: function_.arguments,
        description: function_.description,
        hasResponse: function_.hasResponse === true
      }
    }
  }
  return result
}

function collectState (homeAssistant: HomeAssistantApi,
  devices: Map<string, DeviceEntry>): FunctionStateServerStateResponse {
  const result: FunctionStateServerStateResponse = {}
  for (const device of devices.values()) {
    result[device.stateProvider.name] = {
      description: device.stateProvider.description,
      value: device.stateProvider.format(snapshotEntity(homeAssistant, device.entityId))
    }
  }
  return result
}

function configStamp (): number {
  try { return statSync(CONFIG_PATH).mtimeMs } catch { return 0 }
}

function deviceOf (devices: Map<string, DeviceEntry>, name: string): DeviceEntry | undefined {
  for (const entry of devices.values()) {
    if (entry.functions.some(f => f.name === name)) return entry
  }
  return undefined
}

function findFunction (devices: Map<string, DeviceEntry>,
  name: string): DeviceEntry['functions'][number] | undefined {
  for (const device of devices.values()) {
    const function_ = device.functions.find(f => f.name === name)
    if (function_) {
      return function_
    }
  }
  return undefined
}

/**
 * home-functions exposes Home Assistant devices (selected by their HA labels) to the
 * processor, using the same function/state HTTP contract as function-state-server.
 */
function MainService ({ context, hass, lifecycle }: TServiceParams) {
  const homeAssistant: HomeAssistantApi = createHomeAssistantApi(hass, logger)

  /**
   * Rebuilt on demand from the live websocket-synced registry, so newly
   * labeled devices appear without a restart.
   */
  let devicesCache: undefined | { configStamp: number; devices: Map<string, DeviceEntry>; updatedAt: number, }
  let devicesPromise: Promise<Map<string, DeviceEntry>> | undefined
  // A label, name, alias or area change in HA: the next request builds a fresh list.
  for (const event of REGISTRY_EVENTS) {
    hass.socket.onEvent({ context, event, exec: () => { devicesCache = undefined; homeAssistant.invalidate?.() } })
  }

  async function getDevices (shouldRefresh = false): Promise<Map<string, DeviceEntry>> {
    const now = Date.now()
    const stamp = configStamp()
    const isFresh = devicesCache?.configStamp === stamp && now - devicesCache.updatedAt < DEVICE_CACHE_MS
    if (!shouldRefresh && devicesCache && isFresh) {
      return devicesCache.devices
    }
    if (devicesPromise) {
      return devicesPromise
    }
    devicesPromise = (async () => {
      const devices = await buildDevices(homeAssistant, loadConfig(CONFIG_PATH))
      const previous = devicesCache?.devices
      for (const device of devices.values()) {
        if (!previous?.has(device.entityId)) {
          logger.info(`Exposed '${device.entityId}' as '${device.slug}' ` +
            `(${device.functions.length} functions)`)
        }
      }
      devicesCache = { configStamp: stamp, devices, updatedAt: Date.now() }
      return devices
    })()
    try {
      return await devicesPromise
    } finally {
      devicesPromise = undefined
    }
  }

  lifecycle.onReady(async () => {
    try {
      await homeAssistant.loadServiceIndex()
    } catch (error: unknown) {
      logger.error(`Failed to load Home Assistant services: ${String(error)}`)
    }
    void getDevices()
    startHttpServer(homeAssistant, getDevices)
  })
}

function startHttpServer (homeAssistant: HomeAssistantApi,
  getDevices: (shouldRefresh?: boolean) => Promise<Map<string, DeviceEntry>>): void {
  const app = express()
  const activity = new ActivityJournal(process.env.ALICE_EVENTS_PATH)
  const accessToken = process.env.HOME_FUNCTIONS_TOKEN
  app.use((request, response, next) => {
    if (!accessToken || request.path === '/health') { next(); return }
    const expected = Buffer.from(`Bearer ${accessToken}`)
    const supplied = Buffer.from(request.get('authorization') ?? '')
    if (expected.length !== supplied.length || !timingSafeEqual(expected, supplied)) {
      response.sendStatus(401); return
    }
    next()
  })
  app.use(express.json())
  // Only the authenticated local manager can enumerate unexposed HA entities.
  app.get('/inventory', async (request, response) => {
    if (!['127.0.0.1', '::1', '::ffff:127.0.0.1'].includes(request.ip ?? '')) {
      response.sendStatus(403); return
    }
    try {
      await homeAssistant.loadServiceIndex()
      const config = loadConfig(CONFIG_PATH)
      const all = await buildDevices(homeAssistant, { ...config, entities: {}, expose_all: true })
      const registryItems = await homeAssistant.getRegistry()
      const registry = new Map(registryItems.map(item => [item.entityId, item]))
      const entities = []
      for (const item of all.values()) {
        if (!item.voicePhrases) {
          entities.push({
            controllable: item.functions.some(action => !action.hasResponse),
            entity_id: item.entityId,
            labels: registry.get(item.entityId)?.labels ?? [],
            name: item.name
          })
        }
      }
      response.json({ entities })
    } catch {
      response.status(503).json({ error: 'Не удалось обновить устройства Home Assistant. Попробуйте ещё раз.' })
    }
  })
  app.get('/events', async (_, response) => {
    try { response.json({ events: await activity.list() }) } catch { response.status(503).json({ error: 'Журнал временно недоступен.' }) }
  })
  app.post('/events', async (request, response) => {
    const parsed = ActivityEvent.safeParse(request.body)
    if (!parsed.success) { response.status(400).json({ error: 'Invalid activity event' }); return }
    if (request.get('x-alice-speaker') !== parsed.data.speaker_id) { response.sendStatus(403); return }
    try { await activity.append(parsed.data); response.json({ accepted: true }) } catch { response.status(503).json({ error: 'Activity storage unavailable' }) }
  })
  app.post('/preview', async (request, response) => {
    const previewBody = z.object({ area: z.string().max(100).optional(), text: z.string().min(1).max(2000) })
    const body = previewBody.safeParse(request.body)
    const speaker = request.get('x-alice-speaker')
    if (!speaker || !body.success) { response.status(400).json({ error: 'Invalid preview' }); return }
    response.json(previewCommand(body.data.text, body.data.area, speaker, await getDevices()))
  })
  app.get('/dictionary', async (request, response) => {
    const speaker = request.get('x-alice-speaker')
    const devices = speakerDevices(await getDevices(), speaker)
    let events: ActivityRecord[] = []
    try { events = await activity.list() } catch { /* the page still shows the table */ }
    // Aliases live in HA and serve every speaker, so misses are collected from all of them.
    response.json(dictionaryReport(devices, events))
  })

  // Written only by an explicit button in settings; the answer is always 200 so
  // the settings page can show the reason.
  app.post('/dictionary/alias', async (request, response) => {
    const aliasBody = z.object({
      alias: z.string().trim().min(2).max(60), entity_id: z.string().max(200), remove: z.boolean().optional()
    }).strict()
    const body = aliasBody.safeParse(request.body)
    const devices = await getDevices()
    const device = body.success ? devices.get(body.data.entity_id) : undefined
    if (!device || !body.success || device.voicePhrases) {
      response.json({ error: 'Устройство недоступно Алисе.', saved: false })
      return
    }
    if (body.data.remove) {
      const result = await homeAssistant.removeEntityAlias(device.entityId, body.data.alias)
      response.json(result === 'removed' ? { saved: true } : { error: 'Это имя задано не в Home Assistant.', saved: false })
      return
    }
    const owner = aliasConflict(body.data.alias, device.entityId, devices)
    if (owner) {
      response.json({ error: `Так уже называется «${owner}».`, saved: false })
      return
    }
    await homeAssistant.addEntityAlias(device.entityId, body.data.alias)
    response.json({ saved: true })
  })

  // Speaker upgrades keep their own config, so routes reach them with this table.
  const shippedRules = async (): Promise<undefined | { rules?: unknown[] }> => {
    if (!process.env.ALICE_ROUTING_PATH) return undefined
    try {
      const config = JSON.parse(await readFile(process.env.ALICE_ROUTING_PATH, 'utf8')) as { routing?: { rules?: unknown[] } }
      return config.routing
    } catch { return undefined }
  }
  const publishedRouting = async (): Promise<unknown> => {
    const routing = await shippedRules()
    if (!routing) return undefined
    const { phrases } = await readMusicSettings(process.env.ALICE_MUSIC_PATH)
    return { ...routing, rules: [...phraseRules(phrases), ...keptRules(routing.rules ?? [], phrases)] }
  }
  // The panel shows the whole base: built-ins, the owner's edits and the rules, with the routing for hints.
  const phraseBase = async (): Promise<unknown> => {
    const { phrases } = await readMusicSettings(process.env.ALICE_MUSIC_PATH)
    const routing = await shippedRules()
    const rules = ruleList(routing?.rules ?? [], phrases)
    return { ...phrases, builtin: BUILTIN, routing: await publishedRouting(), rules }
  }
  app.get('/phrases', async (_, response) => {
    response.json(await phraseBase())
  })
  app.post('/phrases', async (request, response) => {
    const parsed = PhrasesSchema.safeParse(request.body)
    if (!parsed.success) { response.status(400).json({ error: 'Проверьте фразы: 2–60 букв или цифр.' }); return }
    try {
      const settings = await readMusicSettings(process.env.ALICE_MUSIC_PATH)
      await writeMusicSettings(process.env.ALICE_MUSIC_PATH, { ...settings, phrases: parsed.data })
      response.json(await phraseBase())
    } catch { response.status(503).json({ error: 'Не удалось сохранить фразы.' }) }
  })
  app.get('/music', async (_, response) => {
    response.json(await readMusicSettings(process.env.ALICE_MUSIC_PATH))
  })
  // The manager forwards every write as POST.
  app.post('/music', async (request, response) => {
    const parsed = MusicSettingsSchema.safeParse(request.body)
    if (!parsed.success) { response.status(400).json({ error: 'Invalid music settings' }); return }
    try {
      await writeMusicSettings(process.env.ALICE_MUSIC_PATH, parsed.data)
      response.json(parsed.data)
    } catch { response.status(503).json({ error: 'Не удалось сохранить настройки музыки.' }) }
  })
  app.post('/relay', async (request, response) => {
    const parsed = RelayRequestSchema.safeParse(request.body)
    if (!parsed.success) { response.status(400).json({ error: 'Invalid relay' }); return }
    const speaker = relaySpeaker(await readSpeakers(process.env.ALICE_SPEAKERS_PATH), parsed.data.room)
    if (!speaker) { response.status(404).json({ error: 'Unknown room' }); return }
    const { relay_intro: intro } = await readMusicSettings(process.env.ALICE_MUSIC_PATH)
    try {
      await homeAssistant.callService('media_player', 'play_media', {
        entity_id: speaker.media_entity,
        media_content_id: relayText(intro, parsed.data.message),
        media_content_type: 'text'
      })
      response.json({ ok: true })
    } catch { response.status(502).json({ error: 'Speaker did not answer' }) }
  })
  app.post('/relay-player', async (request, response) => {
    const parsed = RelayPlayerRequestSchema.safeParse(request.body)
    if (!parsed.success) { response.status(400).json({ error: 'Invalid relay player command' }); return }
    const speaker = relaySpeaker(await readSpeakers(process.env.ALICE_SPEAKERS_PATH), parsed.data.room)
    if (!speaker) { response.status(404).json({ error: 'Unknown room' }); return }
    try {
      await homeAssistant.callService('media_player', RELAY_PLAYER_SERVICES[parsed.data.action], {
        entity_id: speaker.media_entity
      })
      response.json({ ok: true })
    } catch { response.status(502).json({ error: 'Speaker did not answer' }) }
  })
  // Speakers report their player as it changes; the manager reads it for the panel.
  // Newer bridges also send their health and system figures, so the app needs no polling.
  const nowPlaying = new Map<string, { at: number; health?: unknown; system?: unknown; value: unknown }>()
  // The manager waits here instead of asking every second: a speaker's report wakes it.
  const reportWaiters = new Set<() => void>()
  const reports = (): Record<string, unknown> => Object.fromEntries(nowPlaying)
  const PlayerField = z.union([z.string().max(2048), z.number()])
  const Bag = z.record(z.string(), z.unknown()).optional()
  const NowPlayingSchema = z.object({
    health: Bag, now_playing: z.record(z.string(), PlayerField).nullable(), system: Bag
  })
  app.post('/now-playing', (request, response) => {
    const parsed = NowPlayingSchema.safeParse(request.body); const speaker = request.get('x-alice-speaker')
    const isTooBig = JSON.stringify(request.body).length > 32_768
    if (isTooBig || !speaker || speaker.length > 64 || !parsed.success) { response.status(400).json({ error: 'Invalid player state' }); return }
    const { health, now_playing: value, system } = parsed.data
    nowPlaying.set(speaker, { at: Date.now(), health, system, value })
    for (const wake of reportWaiters) wake()
    response.json({ ok: true })
  })
  app.get('/now-playing', (_, response) => {
    response.json(reports())
  })
  // Answers as soon as any speaker reported after `since` (ms), or after 10 s anyway.
  app.get('/now-playing-wait', (request, response) => {
    const since = Number(request.query.since) || 0
    const isNewer = (): boolean => {
      for (const entry of nowPlaying.values()) if (entry.at > since) return true
      return false
    }
    if (isNewer()) { response.json(reports()); return }
    const done = (): void => {
      clearTimeout(timer)
      reportWaiters.delete(done)
      if (!response.headersSent) response.json(reports())
    }
    const timer = setTimeout(done, 10_000)
    reportWaiters.add(done)
    response.on('close', () => { clearTimeout(timer); reportWaiters.delete(done) })
  })
  app.get('/voice-phrases', async (request, response) => {
    const commands = []
    const devices = await getDevices()
    for (const device of devices.values()) {
      if (device.voicePhrases) commands.push({ enabled: isSpeakerAllowed(device.entityId, request.get('x-alice-speaker')), phrases: device.voicePhrases, target: device.entityId })
    }
    // Not a real script: the speaker keeps only these targets, and resolves every
    // match through /resolve, so this entry just carries the local dictionary.
    const allowed = speakerDevices(devices, request.get('x-alice-speaker'))
    const local = localVoicePhrases(allowed)
    if (local.length > 0) commands.push({ enabled: true, phrases: local, target: 'script.alice_local_dictionary' })
    const revision = createHash('sha256').update(JSON.stringify(commands)).digest('hex').slice(0, 16)
    const music = await readMusicSettings(process.env.ALICE_MUSIC_PATH)
    const body = JSON.stringify({
      commands,
      device_names: deviceVoiceNames(allowed),
      music_source: speakerSource(music, request.get('x-alice-speaker')),
      phrases: bridgePhrases(music.phrases),
      relay_rooms: relayRooms(await readSpeakers(process.env.ALICE_SPEAKERS_PATH)),
      revision,
      routing: await publishedRouting()
    })
    // Speakers ask every few seconds; an unchanged table goes back without a body.
    const tag = '"' + createHash('sha256').update(body).digest('hex').slice(0, 32) + '"'
    if (request.get('if-none-match') === tag) { response.status(304).end(); return }
    response.set('ETag', tag).type('application/json').send(body)
  })

  /**
   * Metadata-dependent request bodies. Metadata is accepted (and validated) but
   * ignored: the exposed Home Assistant devices do not depend on processor
   * session metadata, so PUT returns the same data as GET.
   */
  const metadataRequest = z.object({
    metadata: z.record(z.string(), z.any()).default({}),
    sessionId: z.string().optional()
  })

  const argumentValues = z.record(z.string(), z.union([z.string(), z.number()]))

  const callFunctionRequest = z.object({
    arguments: argumentValues.nullish().transform(value => value ?? {}),
    metadata: z.record(z.string(), z.any()).default({}),
    name: z.string(),
    sessionId: z.string().optional()
  })

  // Stateless, authenticated MCP: read-only tools only; never exposes service calls.
  app.post('/mcp', async (request, response) => {
    const mcpParameters = z.object({
      arguments: z.record(z.string(), z.unknown()).optional(), name: z.string().optional()
    })
    const parsed = z.object({
      id: z.union([z.string(), z.number(), z.null()]).optional(),
      jsonrpc: z.literal('2.0'),
      method: z.string(),
      params: mcpParameters.optional()
    }).safeParse(request.body)
    if (!parsed.success) {
      response.status(400).json({ error: 'invalid_jsonrpc' }); return
    }
    const message = parsed.data
    if (message.id === undefined) { response.sendStatus(202); return }
    const reply = (result: unknown): void => { response.json({ id: message.id, jsonrpc: '2.0', result }) }
    if (message.method === 'initialize') {
      reply({
        capabilities: { tools: { listChanged: false } },
        protocolVersion: '2025-03-26',
        serverInfo: { name: 'alice-home-read', version: '1.0.0' }
      }); return
    }
    if (message.method === 'ping') { reply({}); return }
    if (message.method === 'tools/list') { reply({ tools: READ_TOOLS }); return }
    if (message.method !== 'tools/call' || !message.params?.name || READ_TOOLS.every(t => t.name !== message.params?.name)) {
      response.json({ error: { code: -32_601, message: 'Unknown method or tool' }, id: message.id, jsonrpc: '2.0' }); return
    }
    try {
      const arguments_ = message.params.arguments ?? {}
      const result = await callReadTool(message.params.name, arguments_, homeAssistant, await getDevices())
      reply({ content: [{ text: JSON.stringify(result), type: 'text' }], isError: false })
    } catch {
      reply({ content: [{ text: 'Home Assistant read failed. Check the exposed entity and period; do not invent a result.', type: 'text' }], isError: true })
    }
  })

  // metadata-independent state
  app.post('/resolve', async (request, response) => {
    const body = z.object({
      area: z.string().max(100).optional(),
      execute: z.boolean().optional(),
      text: z.string().max(2000),
      voice_only: z.boolean().optional()
    }).safeParse(request.body)
    if (!body.success) { response.status(400).json({ error: 'Invalid command' }); return }
    const devices = speakerDevices(await getDevices(), request.get('x-alice-speaker'))
    const result = resolveLightCommand(body.data.text, body.data.area, devices, body.data.voice_only)
    const isClarification = result.calls.length === 0 && (result.answer?.endsWith('?') ?? false)
    // With execute the speaker gets the outcome in the same answer: one request per
    // command instead of one more per call. The checks are those of POST /functions.
    const results = body.data.execute === true && result.matched && result.calls.length > 0
      ? await executeCalls(result.calls, devices)
      : undefined
    const isVoiceMatch = body.data.voice_only === true && result.matched
    response.json({ ...result, clarify: isClarification, results, voice_match: isVoiceMatch })
  })

  async function executeCalls (calls: { arguments: Record<string, number | string>; name: string }[],
    devices: Map<string, DeviceEntry>): Promise<Record<string, unknown>[]> {
    const outcomes: Record<string, unknown>[] = []
    for (const call of calls) {
      const started = Date.now()
      const function_ = findFunction(devices, call.name)
      const device = deviceOf(devices, call.name)
      if (!function_ || !device) {
        outcomes.push({ error: 'No such function exists', name: call.name })
        continue
      }
      try {
        const outcome = await executeFunction(homeAssistant, device, function_, call.arguments)
        logger.info(`Function '${call.name}': ${outcome.execution?.status ?? 'read'}; ${Date.now() - started}ms`)
        outcomes.push({ name: call.name, ...outcome })
      } catch (error: unknown) {
        logger.warn(`Failed to call '${call.name}': ${String(error)}`)
        outcomes.push({ error: 'Call failed', name: call.name })
      }
    }
    return outcomes
  }

  app.get('/state', async (_, response) => {
    response.status(200).json(collectState(homeAssistant, await getDevices()))
  })

  // metadata-dependent state
  app.put('/state', async (request, response) => {
    metadataRequest.parse(request.body ?? {})
    response.status(200).json(collectState(homeAssistant, await getDevices()))
  })

  // metadata-independent functions
  app.get('/functions', async (request, response) => {
    const devices = speakerDevices(await getDevices(), request.get('x-alice-speaker'))
    response.status(200).json(collectFunctions(devices))
  })

  // metadata-dependent functions
  app.put('/functions', async (request, response) => {
    metadataRequest.parse(request.body ?? {})
    const devices = speakerDevices(await getDevices(), request.get('x-alice-speaker'))
    response.status(200).json(collectFunctions(devices))
  })

  // invoke function
  app.post('/functions', (request, response) => {
    const parsed = callFunctionRequest.safeParse(request.body ?? {})
    if (!parsed.success) { response.status(400).json({ error: 'Invalid function call' }); return }
    const body = parsed.data
    const started = Date.now()
    void (async () => {
      try {
        // The cached list follows HA's registry events, so exposure is current here.
        const devices = speakerDevices(await getDevices(), request.get('x-alice-speaker'))
        const function_ = findFunction(devices, body.name)
        let device: DeviceEntry | undefined
        for (const entry of devices.values()) {
          if (entry.functions.some(f => f.name === body.name)) { device = entry; break }
        }
        if (!function_ || !device) { response.status(404).json({ error: 'No such function exists' }); return }
        const result = await executeFunction(homeAssistant, device, function_, body.arguments)
        logger.info(`Function '${body.name}': ${result.execution?.status ?? 'read'}; ${Date.now() - started}ms`)
        response.status(200).json(result)
      } catch (error: unknown) {
        logger.warn(`Failed to call '${body.name}': ${String(error)}`)
        response.status(500).json({ error: String(error) })
      }
    })()
  })

  addSendspinRoutes(app)

  app.get('/health', (_, response) => {
    response.status(200).json({ status: 'ok' })
  })

  app.listen(PORT, error => {
    if (error) {
      logger.fatal(`Failed to start on :${PORT}: ${error}`)
      return
    }
    logger.info(`Serving functions and states on :${PORT}`)
  })
}

export const HOME_APPLICATION = CreateApplication({
  libraries: [LIB_HASS],
  name: 'home_functions',
  services: { main: MainService }
})

declare module '@digital-alchemy/core' {
  export interface LoadedModules {
    home_functions: typeof HOME_APPLICATION;
  }
}

// The library traces every service list and socket step; the app log keeps info and up.
// ALICE_LOG_LEVEL=trace brings the detail back for debugging.
const LOG_LEVELS = ['trace', 'debug', 'info', 'warn', 'error', 'fatal'] as const
const logLevel = LOG_LEVELS.find(level => level === process.env.ALICE_LOG_LEVEL) ?? 'info'
void HOME_APPLICATION.bootstrap({ configuration: { boilerplate: { LOG_LEVEL: logLevel } } }).catch((error: unknown) => {
  logger.fatal(`Failed to bootstrap: ${String(error)}`)
  process.exit(1)
})
