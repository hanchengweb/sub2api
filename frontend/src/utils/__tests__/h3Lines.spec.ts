import { describe, expect, it } from 'vitest'
import { H3_FALLBACK_SPECS, h3DisplayName, h3SpecsFromCapabilities, isH3LineName, isH3Model, type VideoCapabilities } from '../h3Lines'
import { resolveModelLabel } from '../modelDisplayName'

const caps = (over: Partial<VideoCapabilities> = {}): VideoCapabilities => ({
  model: 'MiniMax-H3', policy_version: 3, resolutions: ['480P', '768P', '1080P', '2K'], default_resolution: '768P',
  duration: { min: 4, max: 15 }, max_reference_images: 5, reference_audio: false, adaptive_ratio_without_image: false, ...over
})

describe('H3 名字', () => {
  it('旧名和两个线路名都是 H3，其他不是', () => {
    for (const name of ['MiniMax-H3', 'minimax-h3', 'MiniMax-H3-lite', 'MiniMax-H3-CompShare', 'MiniMax-H3-Metaso']) {
      expect(isH3Model(name), name).toBe(true)
    }
    for (const name of ['', 'kling-v3', 'MiniMax-H3-Other', 'minimax-h3-metaso', 'MiniMax-H3-Metaso2']) {
      expect(isH3Model(name), name).toBe(false)
    }
  })

  it('线路名只认字面一致，旧名不是线路名', () => {
    expect(isH3LineName('MiniMax-H3-CompShare')).toBe(true)
    expect(isH3LineName(' MiniMax-H3-Metaso ')).toBe(true)
    expect(isH3LineName('MiniMax-H3')).toBe(false)
    expect(isH3LineName('minimax-h3-metaso')).toBe(false)
  })

  it('任何名字展示出来都不带线路与厂商', () => {
    expect(h3DisplayName('MiniMax-H3-CompShare')).toBe('MiniMax H3')
    expect(h3DisplayName('MiniMax-H3-Metaso')).toBe('MiniMax H3')
    expect(h3DisplayName('MiniMax-H3')).toBe('')
    expect(resolveModelLabel('MiniMax-H3-Metaso')).toBe('MiniMax H3')
    expect(resolveModelLabel('MiniMax-H3-CompShare')).toBe('MiniMax H3')
    expect(resolveModelLabel('MiniMax-H3')).toBe('MiniMax-H3')
  })
})

describe('H3 参数选项取自能力接口', () => {
  it('把能力接口的响应换成小写的清晰度和整数秒范围', () => {
    expect(h3SpecsFromCapabilities(caps())).toEqual({ resolutions: ['480p', '768p', '1080p', '2k'], defaultResolution: '768p', minSeconds: 4, maxSeconds: 15 })
    expect(h3SpecsFromCapabilities(caps({ resolutions: ['480P', '768P', '1080P', '2K', '4K'], duration: { min: 4, max: 30 } })))
      .toEqual({ resolutions: ['480p', '768p', '1080p', '2k', '4k'], defaultResolution: '768p', minSeconds: 4, maxSeconds: 30 })
  })

  it('默认清晰度不在列表里时取第一档', () => {
    expect(h3SpecsFromCapabilities(caps({ resolutions: ['1080P', '2K'], default_resolution: '768P' })).defaultResolution).toBe('1080p')
  })

  it('取不到或响应不合理时退回两条线路的并集', () => {
    expect(h3SpecsFromCapabilities(null)).toEqual(H3_FALLBACK_SPECS)
    expect(h3SpecsFromCapabilities(undefined)).toEqual(H3_FALLBACK_SPECS)
    expect(h3SpecsFromCapabilities(caps({ resolutions: [] }))).toEqual(H3_FALLBACK_SPECS)
    expect(h3SpecsFromCapabilities(caps({ duration: { min: 9, max: 4 } }))).toEqual(H3_FALLBACK_SPECS)
    expect(h3SpecsFromCapabilities(caps({ duration: { min: 4.5, max: 15 } }))).toEqual(H3_FALLBACK_SPECS)
    expect(H3_FALLBACK_SPECS).toEqual({ resolutions: ['480p', '768p', '1080p', '2k', '4k'], defaultResolution: '768p', minSeconds: 4, maxSeconds: 30 })
  })
})
