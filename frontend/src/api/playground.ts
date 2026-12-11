import { buildApiUrl } from './url'
import { newId } from '@/utils/playgroundStore'
import { H3_MODEL, isH3Model, type VideoCapabilities } from '@/utils/h3Lines'

/**
 * 在线使用页的网关代理客户端。
 *
 * 走 /api/v1/playground/* 而不是直连 /v1/*：网页端拿不到明文 API key
 * （只在创建时显示一次），后端用登录态 JWT 认证后再取该用户自己的密钥调网关。
 */

export interface ChatMessage {
  role: 'user' | 'assistant' | 'system'
  content: string
}

export interface StreamCallbacks {
  /** 每收到一个增量片段回调一次 */
  onDelta: (text: string) => void
  /** 流正常结束 */
  onDone?: () => void
}

function authHeaders(): Record<string, string> {
  return {
    Authorization: `Bearer ${localStorage.getItem('auth_token') ?? ''}`,
    'Content-Type': 'application/json'
  }
}

/**
 * 把网关返回的错误体解析成可读信息；解析不出就退回状态码。
 *
 * 错误码有两种位置：OpenAI 风格嵌在 error 里，网关自己的鉴权/计费错误放在顶层
 * （实测余额不足回的是 {"code":"INSUFFICIENT_BALANCE","message":...}）。两处都取，
 * 否则调用方拿不到码，只能拿一句英文原文去展示。
 */
async function toError(response: Response): Promise<Error> {
  const payload = (await response.json().catch(() => ({}))) as {
    error?: { message?: string; code?: string }
    message?: string
    code?: string
  }
  const message = payload.error?.message || payload.message || `请求失败 (${response.status})`
  const error = new Error(message)
  Object.assign(error, {
    status: response.status,
    code: payload.error?.code || payload.code
  })
  return error
}

/** 该错误是否为「余额不足」。 */
export function isInsufficientBalance(err: unknown): boolean {
  if (!(err instanceof Error)) return false
  return (err as Error & { code?: string }).code === 'INSUFFICIENT_BALANCE'
}

export interface PlaygroundModel {
  id: string
}

/**
 * 列出当前用户可调的模型。
 *
 * 走网关 /v1/models 而不是模型广场：广场按定价配置拼装，会漏掉没配定价行的
 * 模型——线上实测组 4 有 7 个可调模型，广场只回 6 个，漏的正是视频模型。
 */
export async function listModels(options?: { signal?: AbortSignal }): Promise<string[]> {
  const response = await fetch(buildApiUrl('/playground/models'), {
    headers: authHeaders(),
    signal: options?.signal
  })
  if (!response.ok) throw await toError(response)
  const payload = (await response.json()) as { data?: PlaygroundModel[] }
  return (payload.data ?? []).map((m) => m.id).filter(Boolean)
}

/**
 * 视频模型 MiniMax-H3 当前能接的参数范围（清晰度、时长等），随运营配置变化，所以每次进入都取。
 * 取不到返回 null，页面退回两条线路的并集，超出当前范围的请求由网关提交前拒绝并说明（不扣积分）。
 */
export async function getVideoCapabilities(options?: { signal?: AbortSignal }): Promise<VideoCapabilities | null> {
  try {
    const response = await fetch(buildApiUrl(`/playground/capabilities/video?model=${encodeURIComponent(H3_MODEL)}`), {
      headers: authHeaders(),
      signal: options?.signal
    })
    if (!response.ok) return null
    return (await response.json()) as VideoCapabilities
  } catch {
    return null
  }
}

/**
 * 流式对话。
 *
 * 用 fetch + ReadableStream 而不是 EventSource：后者只支持 GET，带不了消息体，
 * 也带不了 Authorization 头。
 */
export async function streamChat(
  model: string,
  messages: ChatMessage[],
  callbacks: StreamCallbacks,
  options?: { signal?: AbortSignal }
): Promise<void> {
  const response = await fetch(buildApiUrl('/playground/chat/completions'), {
    method: 'POST',
    headers: authHeaders(),
    body: JSON.stringify({ model, messages, stream: true }),
    signal: options?.signal
  })
  if (!response.ok) throw await toError(response)

  const reader = response.body?.getReader()
  if (!reader) throw new Error('响应没有可读流')

  const decoder = new TextDecoder()
  let buffer = ''

  for (;;) {
    const { done, value } = await reader.read()
    if (done) break
    buffer += decoder.decode(value, { stream: true })

    // SSE 以空行分隔事件，但增量片段一行一个 data:，按行切分即可。
    // 最后一段可能不完整，留在 buffer 里等下一个 chunk 补齐。
    const lines = buffer.split('\n')
    buffer = lines.pop() ?? ''

    for (const line of lines) {
      const trimmed = line.trim()
      if (!trimmed.startsWith('data:')) continue
      const payload = trimmed.slice(5).trim()
      if (!payload) continue
      if (payload === '[DONE]') {
        callbacks.onDone?.()
        return
      }
      try {
        const chunk = JSON.parse(payload) as {
          choices?: Array<{ delta?: { content?: string } }>
        }
        const delta = chunk.choices?.[0]?.delta?.content
        if (delta) callbacks.onDelta(delta)
      } catch {
        // 单个片段解析失败不该中断整条流——跳过继续读。
      }
    }
  }
  callbacks.onDone?.()
}

export interface MediaTask {
  id?: string
  /** 上游对任务 id 的字段名不统一，两个都可能出现。 */
  task_id?: string
  request_id?: string
  /** 客户端提交标识；结果未知时保留，不能自动再发 POST。 */
  idempotencyKey?: string
  status?: string
  progress?: number
  error?: { code?: string; message?: string }
}

/**
 * 提交生图任务。
 *
 * 返回体有两种形态：同步渠道直接带 data[].url，异步渠道只给 task id。
 * 这里不做归一化，交给调用方用 mediaTaskId / mediaUrlOf 判别。
 */
export async function createImageTask(
  model: string,
  prompt: string,
  opts: { size?: string; resolution?: string; n?: number; quality?: string },
  options?: { signal?: AbortSignal }
): Promise<MediaTaskResult> {
  const response = await fetch(buildApiUrl('/playground/images/generations'), {
    method: 'POST',
    headers: authHeaders(),
    // quality 必须带上：上游按「清晰度 × 质量」分档收费，不带就按低质量计费
    body: JSON.stringify({
      model,
      prompt,
      n: opts.n ?? 1,
      size: opts.size,
      resolution: opts.resolution,
      quality: opts.quality
    }),
    signal: options?.signal
  })
  if (!response.ok) throw await toError(response)
  return (await response.json()) as MediaTaskResult
}

/** 查询生图任务状态。异步生图的退款同样挂在这条路径上。 */
export async function getImageTask(
  taskId: string,
  options?: { signal?: AbortSignal }
): Promise<MediaTaskResult> {
  const response = await fetch(
    buildApiUrl(`/playground/images/generations/${encodeURIComponent(taskId)}`),
    { headers: authHeaders(), signal: options?.signal }
  )
  if (!response.ok) throw await toError(response)
  return (await response.json()) as MediaTaskResult
}

/** 参考图上传上限，与网关侧 GrokMediaImageUploadMaxBytes 保持一致。 */
export const REFERENCE_IMAGE_MAX_BYTES = 10 * 1024 * 1024
export const REFERENCE_IMAGE_TYPES = ['image/png', 'image/jpeg', 'image/webp', 'image/gif']

/**
 * 上传图生视频用的参考图，返回可公网访问的地址。
 *
 * 上游明确要求「不要直接传 base64，先调上传接口拿公网 URL」，所以这里必须先落一次盘
 * 再把地址塞进生视频请求，不能把图片内容直接塞进 prompt 旁边。
 *
 * 走 /playground/uploads/images 而不是直连网关：网页端只有登录态 JWT，
 * 网关那个接口认的是 API key。字段名固定 file——网关按这个名字取，改了会报
 * 「exactly one file field is required」。
 *
 * 不设 Content-Type：交给浏览器自己带 multipart 的 boundary，手写会漏掉它。
 */
export async function uploadReferenceImage(
  file: File,
  options?: { signal?: AbortSignal }
): Promise<string> {
  const form = new FormData()
  form.append('file', file)
  const response = await fetch(buildApiUrl('/playground/uploads/images'), {
    method: 'POST',
    headers: { Authorization: authHeaders().Authorization },
    body: form,
    signal: options?.signal
  })
  if (!response.ok) throw await toError(response)
  const payload = (await response.json()) as { data?: { url?: string }; url?: string }
  const url = payload.data?.url || payload.url || ''
  if (!url) throw new Error('上传成功但没有返回图片地址')
  return url
}

/**
 * 提交生视频任务（异步，返回 task id）。
 *
 * image 是图生视频的首图地址（上游字段名就叫 image，只收公网 URL、只收一张）。
 * 不传就是文生视频——文档写 image 必填，但实测不带也能出片，所以这里做成可选。
 */
export async function createVideoTask(
  model: string,
  prompt: string,
  opts: { resolution?: string; duration?: number; image?: string; aspect_ratio?: string; idempotencyKey?: string },
  options?: { signal?: AbortSignal }
): Promise<MediaTaskResult> {
  const h3 = isH3Model(model)
  const idempotencyKey = h3 ? opts.idempotencyKey || `h3-${newId()}` : undefined
  let response: Response
  try {
    response = await fetch(buildApiUrl('/playground/videos/generations'), {
      method: 'POST',
      headers: { ...authHeaders(), ...(idempotencyKey ? { 'Idempotency-Key': idempotencyKey } : {}) },
      body: JSON.stringify({
        model,
        prompt,
        resolution: opts.resolution,
        duration: opts.duration,
        ...(opts.aspect_ratio ? { aspect_ratio: opts.aspect_ratio } : {}),
        ...(opts.image ? { image: opts.image } : {})
      }),
      signal: options?.signal
    })
  } catch (err) {
    if (!h3) throw err
    throw Object.assign(err instanceof Error ? err : new Error(String(err)), {
      code: 'h3_submission_unknown', idempotencyKey, noRetry: true
    })
  }
  if (h3 && response.status === 502) {
    const receipt = await response.clone().json().catch(() => null) as MediaTaskResult | null
    if (receipt?.status === 'unknown' && receipt.error?.code === 'h3_submission_unknown'
      && typeof receipt.id === 'string' && /^csh3-[a-f0-9]{16,56}$/.test(receipt.id)
      && receipt.request_id === receipt.id) {
      return { ...receipt, idempotencyKey }
    }
  }
  if (!response.ok) {
    const error = await toError(response)
    if (idempotencyKey) Object.assign(error, { idempotencyKey, noRetry: true })
    throw error
  }
  try {
    return { ...(await response.json()) as MediaTaskResult, ...(idempotencyKey ? { idempotencyKey } : {}) }
  } catch (err) {
    if (!h3) throw err
    throw Object.assign(err instanceof Error ? err : new Error(String(err)), {
      code: 'h3_submission_unknown', idempotencyKey, noRetry: true
    })
  }
}

export interface MediaTaskItem {
  url?: string
  b64_json?: string
}

export interface MediaTaskResult extends MediaTask {
  data?: MediaTaskItem[]
  url?: string
  video?: { url?: string }
  /**
   * 异步生图任务完成时，结果套在 result 里：
   *   {"status":"completed","result":{"type":"image","data":[{"url":"https://..."}]}}
   * 只看顶层 url / data 会取不到，界面就报「任务已完成，但没有返回可用的结果地址」。
   */
  result?: {
    type?: string
    url?: string
    data?: MediaTaskItem[]
  }
}

/**
 * 把上游媒体地址换成本站中转地址。
 *
 * 上游把图片放在 files.toapis.cn，部分网络环境访问不到那个域名——用户换了出口
 * IP 后页面上就只剩碎图。服务器侧一直是通的，所以统一走 /playground/media 代取。
 * 非 http(s) 的（如 base64 data URI）原样返回，不必绕一圈。
 */
export function proxiedMediaUrl(url: string): string {
  // 已经是本站转存地址就直接用，别再套一层中转
  if (url.startsWith('/api/')) return url
  if (!url || !/^https?:\/\//i.test(url)) return url
  return buildApiUrl(`/playground/media?url=${encodeURIComponent(url)}`)
}

/** Media elements cannot send JWT headers; only authenticated fetches reach this endpoint. */
export async function fetchMediaBlob(url: string, signal?: AbortSignal): Promise<Blob> {
  const inline = /^data:(image\/(png|jpeg|webp|gif|avif)|video\/(mp4|webm));base64,/i.test(url)
  // 本站转存地址是以 /api/ 开头的相对路径，不走 http(s) 那条判断
  const local = url.startsWith('/api/')
  if (!inline && !local && !/^https?:\/\//i.test(url)) throw new Error('Unsupported media URL')
  const response = await fetch(inline ? url : proxiedMediaUrl(url), {
    headers: inline ? undefined : { Authorization: authHeaders().Authorization },
    signal
  })
  if (!response.ok) throw await toError(response)
  const blob = await response.blob()
  if (!/^(image\/(png|jpeg|webp|gif|avif)|video\/(mp4|webm|quicktime))$/i.test(blob.type) || !blob.size) {
    throw new Error('Invalid media response')
  }
  return blob
}

/**
 * 把上游生成结果转存到本站，返回可长期访问的地址。
 *
 * 必须做这一步：上游结果 **24 小时后过期**（实测 created_at 16:00:32 →
 * expires_at 次日 16:00:49）。会话里存的是地址不是图片本身，过了一天
 * 连同一台电脑同一浏览器都打不开，用户会以为是我们把图弄丢了。
 *
 * 失败不抛错，原样退回上游地址：转存不成（磁盘紧张、类型不认识）时，
 * 用户这一刻仍然该看得见刚生成的图——只是它 24 小时后会失效。
 */
export async function persistMedia(
  urls: string[],
  kind: 'image' | 'video',
  taskId: string,
  options?: { signal?: AbortSignal }
): Promise<string[]> {
  if (!urls.length) return urls
  try {
    const response = await fetch(buildApiUrl('/playground/media/persist'), {
      method: 'POST',
      headers: authHeaders(),
      body: JSON.stringify({ urls, kind, task_id: taskId }),
      signal: options?.signal
    })
    if (!response.ok) return urls
    const payload = (await response.json()) as { data?: Array<{ source_url?: string; url?: string }> }
    const mapped = new Map((payload.data ?? []).map(item => [item.source_url, item.url]))
    return urls.map(url => mapped.get(url) || url)
  } catch {
    return urls
  }
}

/** 取任务 id。上游用 id 还是 task_id 不统一，两个都认。 */
export function mediaTaskId(task: MediaTaskResult): string {
  return task.id || task.task_id || ''
}

/**
 * 从任务结果里取出可直接渲染的媒体地址。
 *
 * 覆盖三种返回形态：顶层 url、data[].url、data[].b64_json（转成 data URI）。
 * 取不到返回空串，由调用方决定是继续轮询还是报错。
 */
export function mediaUrlOf(task: MediaTaskResult): string {
  return mediaUrlsOf(task)[0] ?? ''
}

export function mediaUrlsOf(task: MediaTaskResult): string[] {
  const pick = (item?: MediaTaskItem): string => {
    if (!item) return ''
    if (item.url) return item.url
    if (item.b64_json) return `data:image/png;base64,${item.b64_json}`
    return ''
  }
  return [...new Set([
    task.url, task.video?.url, ...(task.data ?? []).map(pick),
    task.result?.url, ...(task.result?.data ?? []).map(pick)
  ].filter((url): url is string => Boolean(url)))]
}

/**
 * 查询视频任务状态。
 *
 * 必须走代理：失败任务的退款挂在这条路径上，前端直连网关拿不到用户密钥，
 * 退款就永远触发不了。
 */
export async function getVideoTask(
  taskId: string,
  options?: { signal?: AbortSignal }
): Promise<MediaTaskResult> {
  const response = await fetch(buildApiUrl(`/playground/videos/${encodeURIComponent(taskId)}`), {
    headers: authHeaders(),
    signal: options?.signal
  })
  if (!response.ok) throw await toError(response)
  return (await response.json()) as MediaTaskResult
}

/** 任务是否已进入终态。 */
export function isTerminalStatus(status: string | undefined): boolean {
  const s = (status ?? '').toLowerCase()
  return ['success', 'succeeded', 'completed', 'failed', 'failure', 'error', 'cancelled', 'canceled', 'blocked'].includes(s)
}

/** 终态是否为失败。 */
export function isFailedStatus(status: string | undefined): boolean {
  const s = (status ?? '').toLowerCase()
  return ['failed', 'failure', 'error', 'cancelled', 'canceled', 'blocked'].includes(s)
}

/**
 * 服务端会话同步。
 *
 * 会话此前只存浏览器 localStorage：换台电脑或重新登录后连列表都是空的，
 * 生成结果已经落盘也照样看不到。这几个接口把会话搬到服务端。
 *
 * 三个函数都不抛错、失败静默退回：同步断了用户还能照常对话（本地缓存仍在），
 * 而把「后台同步失败」弹到对话流里只会打断他正在做的事。
 */
export interface SyncedMessage {
  id: string
  role: string
  content: string
  media_urls?: string[] | null
  media_kind?: string | null
  task_id?: string | null
  error?: string | null
  needs_top_up?: boolean
  created_at?: number
}

export interface SyncedConversation {
  id: string
  title: string
  mode: string
  model: string
  updated_at: number
  messages: SyncedMessage[]
}

export async function fetchConversations(options?: { signal?: AbortSignal }): Promise<SyncedConversation[] | null> {
  try {
    const response = await fetch(buildApiUrl('/playground/conversations'), {
      headers: authHeaders(),
      signal: options?.signal
    })
    if (!response.ok) return null
    const payload = (await response.json()) as { data?: SyncedConversation[] }
    return payload.data ?? []
  } catch {
    // null 表示「拿不到服务端数据」，与「服务端确实没有会话」（空数组）区分开：
    // 前者要退回本地缓存，后者说明这是个新设备/新账号，本来就该是空的。
    return null
  }
}

export async function pushConversation(conv: SyncedConversation): Promise<boolean> {
  try {
    const response = await fetch(buildApiUrl(`/playground/conversations/${encodeURIComponent(conv.id)}`), {
      method: 'PUT',
      headers: authHeaders(),
      body: JSON.stringify(conv)
    })
    return response.ok
  } catch {
    return false
  }
}

export async function removeConversation(id: string): Promise<boolean> {
  try {
    const response = await fetch(buildApiUrl(`/playground/conversations/${encodeURIComponent(id)}`), {
      method: 'DELETE',
      headers: authHeaders()
    })
    return response.ok
  } catch {
    return false
  }
}
