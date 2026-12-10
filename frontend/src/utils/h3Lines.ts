/**
 * MiniMax H3 的三个对外名字：
 *
 *   MiniMax-H3            旧名：按账号优先级用，明确没建单才换另一家上游。
 *   MiniMax-H3-CompShare  只走优云（显示「MiniMax H3（优云）」）。
 *   MiniMax-H3-Metaso     只走秘塔（显示「MiniMax H3（秘塔）」）。
 *
 * 网关按名字精确匹配（backend/internal/service/h3_lines.go），这里与之保持一致；
 * 价格两条线路与旧名相同，广场里只配 MiniMax-H3 那一行。
 */
export const H3_MODEL = 'MiniMax-H3'
export const H3_LINE_COMPSHARE = 'MiniMax-H3-CompShare'
export const H3_LINE_METASO = 'MiniMax-H3-Metaso'

export type H3Line = 'compshare' | 'metaso'

/** 旧名（含历史上写过的 -lite 变体）；大小写不敏感，与此前各处的写法一致。 */
const H3_LEGACY_NAME = /^minimax-h3(?:-lite)?$/i

/** 线路名只认字面一致，与网关一致。 */
export function h3LineOf(model: string): H3Line | null {
  const name = model.trim()
  if (name === H3_LINE_COMPSHARE) return 'compshare'
  if (name === H3_LINE_METASO) return 'metaso'
  return null
}

/** 是不是 H3（旧名或任一线路）：决定走 H3 的参数、幂等键与定价口径。 */
export function isH3Model(model: string): boolean {
  return H3_LEGACY_NAME.test(model.trim()) || h3LineOf(model) !== null
}

/** 线路名的展示名；旧名与其他模型返回空串。 */
export function h3DisplayName(model: string): string {
  switch (h3LineOf(model)) {
    case 'compshare':
      return 'MiniMax H3（优云）'
    case 'metaso':
      return 'MiniMax H3（秘塔）'
    default:
      return ''
  }
}

/** 旧名（含 -lite 变体）本身，不含线路名。 */
export function isLegacyH3Name(model: string): boolean {
  return H3_LEGACY_NAME.test(model.trim())
}

/** 控制台里旧名在「已经列出线路」时的展示名：它由网关按优先级自动选一家。 */
export const H3_AUTO_LINE_LABEL = 'MiniMax H3（自动选择线路）'

/** 取价用的名字：线路没有自己的价格行时读 MiniMax-H3 那一行。 */
export function h3PricingFallbackName(model: string): string {
  return h3LineOf(model) ? H3_MODEL : model
}

export interface H3Specs {
  /** 该线路支持的清晰度，小写，与请求里的写法一致。 */
  resolutions: string[]
  maxSeconds: number
}

const ALL_RESOLUTIONS = ['480p', '768p', '1080p', '2k', '4k']

/**
 * 各条线路支持的规格。秘塔没有 4K，时长最多 15 秒（超过 15 秒秘塔整单价格翻倍，网关在提交前拒绝）；
 * 优云与旧名一致：五档清晰度，4 到 30 秒。
 */
export function h3SpecsOf(model: string): H3Specs {
  if (h3LineOf(model) === 'metaso') {
    return { resolutions: ALL_RESOLUTIONS.filter((r) => r !== '4k'), maxSeconds: 15 }
  }
  return { resolutions: [...ALL_RESOLUTIONS], maxSeconds: 30 }
}
