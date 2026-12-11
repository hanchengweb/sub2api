/**
 * MiniMax H3 在用户面前只有一个名字：MiniMax-H3。
 *
 * 走哪条上游线路由运营在后台配置，用户看不到也选不了。网关仍把两个旧线路名当输入别名接受
 * （老版本桌面端会一直提交它们），所以这里要能认出它们，但绝不展示、不让用户选。
 * 视频参数（清晰度、时长）取自网关 GET /v1/capabilities/video，不在前端内置规格表。
 */
export const H3_MODEL = 'MiniMax-H3'
const H3_LINE_COMPSHARE = 'MiniMax-H3-CompShare'
const H3_LINE_METASO = 'MiniMax-H3-Metaso'

/** 旧名（含历史上写过的 -lite 变体）；大小写不敏感，与此前各处的写法一致。 */
const H3_LEGACY_NAME = /^minimax-h3(?:-lite)?$/i

/** 是不是线路名（只认字面一致，与网关一致）。线路名只可能出现在管理员密钥的模型列表里，控制台一律忽略。 */
export function isH3LineName(model: string): boolean {
  const name = model.trim()
  return name === H3_LINE_COMPSHARE || name === H3_LINE_METASO
}

/** 是不是 H3（旧名或任一线路名）：决定走 H3 的参数、幂等键与定价口径。 */
export function isH3Model(model: string): boolean {
  return H3_LEGACY_NAME.test(model.trim()) || isH3LineName(model)
}

/** 线路名的展示名：就是 MiniMax H3，不带线路；其他模型返回空串。 */
export function h3DisplayName(model: string): string {
  return isH3LineName(model) ? 'MiniMax H3' : ''
}

/** 网关 GET /v1/capabilities/video 的响应。 */
export interface VideoCapabilities {
  model: string
  policy_version: number
  resolutions: string[]
  default_resolution: string
  duration: { min: number; max: number }
  max_reference_images: number | null
  reference_audio: boolean
  adaptive_ratio_without_image: boolean
}

export interface H3Specs {
  /** 当前支持的清晰度，小写，与请求里的写法一致。 */
  resolutions: string[]
  defaultResolution: string
  minSeconds: number
  maxSeconds: number
}

/**
 * 取不到能力接口时的选项：两条线路的并集。选了当前线路不接的参数，网关会在提交前拒绝并说明（不扣积分）。
 */
export const H3_FALLBACK_SPECS: H3Specs = {
  resolutions: ['480p', '768p', '1080p', '2k', '4k'],
  defaultResolution: '768p',
  minSeconds: 4,
  maxSeconds: 30
}

/** 能力接口的响应换成控制台用的选项；字段缺失或不合理时整体退回并集。 */
export function h3SpecsFromCapabilities(caps: VideoCapabilities | null | undefined): H3Specs {
  if (!caps || !Array.isArray(caps.resolutions) || caps.resolutions.length === 0) return H3_FALLBACK_SPECS
  const min = Number(caps.duration?.min)
  const max = Number(caps.duration?.max)
  if (!Number.isInteger(min) || !Number.isInteger(max) || min < 1 || max < min) return H3_FALLBACK_SPECS
  const resolutions = caps.resolutions.map((r) => String(r).toLowerCase())
  const wanted = String(caps.default_resolution || '').toLowerCase()
  return {
    resolutions,
    defaultResolution: resolutions.includes(wanted) ? wanted : resolutions[0],
    minSeconds: min,
    maxSeconds: max
  }
}
