import { afterEach, describe, expect, it, vi } from 'vitest'
import { getVideoCapabilities } from '../playground'

afterEach(() => {
  vi.unstubAllGlobals()
  localStorage.clear()
})

describe('视频能力接口', () => {
  it('走 playground 代理并带上 MiniMax-H3 与登录态，原样返回响应', async () => {
    localStorage.setItem('auth_token', 'test-session')
    const body = { model: 'MiniMax-H3', policy_version: 4, resolutions: ['480P', '768P'], default_resolution: '768P', duration: { min: 4, max: 15 },
      max_reference_images: 5, reference_audio: false, adaptive_ratio_without_image: false }
    const fetcher = vi.fn().mockResolvedValue({ ok: true, json: async () => body })
    vi.stubGlobal('fetch', fetcher)

    expect(await getVideoCapabilities()).toEqual(body)

    const [url, init] = fetcher.mock.calls[0]
    expect(String(url)).toContain('/playground/capabilities/video?model=MiniMax-H3')
    expect(init.headers.Authorization).toBe('Bearer test-session')
  })

  it('接口失败、网络出错都返回 null，页面退回默认选项', async () => {
    vi.stubGlobal('fetch', vi.fn().mockResolvedValue({ ok: false, status: 404, json: async () => ({}) }))
    expect(await getVideoCapabilities()).toBeNull()
    vi.stubGlobal('fetch', vi.fn().mockRejectedValue(new TypeError('network down')))
    expect(await getVideoCapabilities()).toBeNull()
  })
})
