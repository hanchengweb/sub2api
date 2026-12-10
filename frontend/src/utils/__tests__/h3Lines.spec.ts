import { describe, expect, it } from 'vitest'
import { H3_AUTO_LINE_LABEL, h3DisplayName, h3LineOf, h3PricingFallbackName, h3SpecsOf, isH3Model, isLegacyH3Name } from '../h3Lines'
import { resolveModelLabel } from '../modelDisplayName'

describe('H3 线路名', () => {
  it('旧名和两条线路都是 H3，其他不是', () => {
    for (const name of ['MiniMax-H3', 'minimax-h3', 'MiniMax-H3-lite', 'MiniMax-H3-CompShare', 'MiniMax-H3-Metaso']) {
      expect(isH3Model(name), name).toBe(true)
    }
    for (const name of ['', 'kling-v3', 'MiniMax-H3-Other', 'minimax-h3-metaso', 'MiniMax-H3-Metaso2']) {
      expect(isH3Model(name), name).toBe(false)
    }
  })

  it('旧名只指 MiniMax-H3 本身，线路不是旧名', () => {
    expect(isLegacyH3Name('MiniMax-H3')).toBe(true)
    expect(isLegacyH3Name(' minimax-h3-lite ')).toBe(true)
    expect(isLegacyH3Name('MiniMax-H3-Metaso')).toBe(false)
    expect(isLegacyH3Name('MiniMax-H3-CompShare')).toBe(false)
    expect(H3_AUTO_LINE_LABEL).toBe('MiniMax H3（自动选择线路）')
  })

  it('线路名只认字面一致，旧名不是线路', () => {
    expect(h3LineOf('MiniMax-H3-CompShare')).toBe('compshare')
    expect(h3LineOf(' MiniMax-H3-Metaso ')).toBe('metaso')
    expect(h3LineOf('MiniMax-H3')).toBeNull()
    expect(h3LineOf('minimax-h3-metaso')).toBeNull()
  })

  it('展示名带线路，旧名不改', () => {
    expect(h3DisplayName('MiniMax-H3-CompShare')).toBe('MiniMax H3（优云）')
    expect(h3DisplayName('MiniMax-H3-Metaso')).toBe('MiniMax H3（秘塔）')
    expect(h3DisplayName('MiniMax-H3')).toBe('')
    expect(resolveModelLabel('MiniMax-H3-Metaso')).toBe('MiniMax H3（秘塔）')
    expect(resolveModelLabel('MiniMax-H3')).toBe('MiniMax-H3')
  })

  it('线路没有自己的价格行时读 MiniMax-H3', () => {
    expect(h3PricingFallbackName('MiniMax-H3-Metaso')).toBe('MiniMax-H3')
    expect(h3PricingFallbackName('MiniMax-H3-CompShare')).toBe('MiniMax-H3')
    expect(h3PricingFallbackName('MiniMax-H3')).toBe('MiniMax-H3')
    expect(h3PricingFallbackName('kling-v3')).toBe('kling-v3')
  })

  it('两条线路只列各自支持的规格', () => {
    expect(h3SpecsOf('MiniMax-H3-Metaso')).toEqual({ resolutions: ['480p', '768p', '1080p', '2k'], maxSeconds: 15 })
    expect(h3SpecsOf('MiniMax-H3-CompShare')).toEqual({ resolutions: ['480p', '768p', '1080p', '2k', '4k'], maxSeconds: 30 })
    expect(h3SpecsOf('MiniMax-H3')).toEqual({ resolutions: ['480p', '768p', '1080p', '2k', '4k'], maxSeconds: 30 })
  })
})
