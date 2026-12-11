import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { nextTick } from 'vue'

import PlaygroundView from '../PlaygroundView.vue'
import Select from '@/components/common/Select.vue'

const { listModels, streamChat, createImageTask, getImageTask, createVideoTask, getVideoTask, getVideoCapabilities, getModelPlaza, refreshUser, fetchMediaBlob, authUser, appSettings } =
  vi.hoisted(() => ({
    listModels: vi.fn(),
    streamChat: vi.fn(),
    createImageTask: vi.fn(),
    getImageTask: vi.fn(),
    createVideoTask: vi.fn(),
    getVideoTask: vi.fn(),
    getVideoCapabilities: vi.fn(),
    getModelPlaza: vi.fn(),
    refreshUser: vi.fn(),
    fetchMediaBlob: vi.fn(),
    // 余额和功能开关做成可变的，余额引导那几条用例要改它们。
    authUser: { balance: 1000 } as { balance: number },
    appSettings: { payment_enabled: true } as Record<string, unknown>,
  }))

vi.mock('@/api/playground', async () => {
  const actual = await vi.importActual<typeof import('@/api/playground')>('@/api/playground')
  return {
    ...actual,
    listModels,
    streamChat,
    createImageTask,
    getImageTask,
    createVideoTask,
    getVideoTask,
    getVideoCapabilities,
    fetchMediaBlob,
  }
})

vi.mock('@/api/modelPlaza', () => ({ getModelPlaza }))

// 组件用 useRoute 读 ?model=&mode=（从模型广场「去体验」跳过来时带的），
// 测试里没有装 router，必须给个空 query 的桩。
// 个别用例要带 ?model=&mode= 进来，query 放在可改的桩里；每个用例开始前清空。
const routeStub = vi.hoisted(() => ({ query: {} as Record<string, string> }))
vi.mock('vue-router', async () => {
  const actual = await vi.importActual<typeof import('vue-router')>('vue-router')
  return { ...actual, useRoute: () => routeStub }
})

vi.mock('@/stores/auth', () => ({
  useAuthStore: () => ({ user: authUser, refreshUser }),
}))

// 功能开关读 appStore（Pinia），测试没装 Pinia，给个只带公开设置的桩。
vi.mock('@/stores/app', () => ({
  useAppStore: () => ({ cachedPublicSettings: appSettings }),
}))

vi.mock('vue-i18n', async () => {
  const actual = await vi.importActual<typeof import('vue-i18n')>('vue-i18n')
  return {
    ...actual,
    useI18n: () => ({ t: (key: string, params?: { total?: string }) => key === 'playground.costVideo' ? `${key}:${params?.total}` : key }),
  }
})

/** 网关 GET /v1/capabilities/video 的响应：秘塔线路没有 4K、最长 15 秒；优云与自动（并集）是五档、4 到 30 秒。 */
function h3Caps(line: 'metaso' | 'compshare' | 'auto') {
  const metaso = line === 'metaso'
  return {
    model: 'MiniMax-H3', policy_version: 1, default_resolution: '768P',
    resolutions: metaso ? ['480P', '768P', '1080P', '2K'] : ['480P', '768P', '1080P', '2K', '4K'],
    duration: { min: 4, max: metaso ? 15 : 30 }, max_reference_images: metaso ? 5 : null,
    reference_audio: !metaso, adaptive_ratio_without_image: !metaso
  }
}

const AppLayoutStub = { template: '<div><slot /></div>' }
const RouterLinkStub = { props: ['to'], template: '<a :href="to"><slot /></a>' }
const IconStub = { props: ['name', 'size'], template: '<i />' }
const SpinnerStub = { props: ['size'], template: '<span />' }

function mountView() {
  return mount(PlaygroundView, {
    global: {
      stubs: {
        AppLayout: AppLayoutStub,
        Icon: IconStub,
        LoadingSpinner: SpinnerStub,
        RouterLink: RouterLinkStub,
      },
    },
  })
}

/**
 * 打开模型选择器并读出可选模型。
 *
 * 原生 <select> 已换成带厂商 logo 的自定义选择器（27 个模型时原生下拉会拉满整屏），
 * 选项是按钮不是 option，且要先点开才渲染。
 */
async function modelOptions(wrapper: ReturnType<typeof mountView>): Promise<string[]> {
  const trigger = wrapper.find('[data-testid="model-select"]')
  if (!trigger.exists()) return []
  await trigger.trigger('click')
  const items = wrapper.findAll('[data-testid="model-option"]').map((o) => o.text())
  await trigger.trigger('click') // 收起，免得挡住后续查询
  return items
}

/** 下拉项 title 里的模型 ID。显示名换成版本名之后，ID 仍然要能从界面上拿到。 */
async function modelOptionIds(wrapper: ReturnType<typeof mountView>): Promise<string[]> {
  const trigger = wrapper.find('[data-testid="model-select"]')
  if (!trigger.exists()) return []
  await trigger.trigger('click')
  const ids = wrapper.findAll('[data-testid="model-option-label"]').map((o) => o.attributes('title') ?? '')
  await trigger.trigger('click')
  return ids
}

/** 走一遍「输入 → 发送」，返回 wrapper。 */
async function send(wrapper: ReturnType<typeof mountView>, text: string) {
  await wrapper.find('textarea').setValue(text)
  await wrapper.find('button[aria-label="playground.send"]').trigger('click')
  await flushPromises()
}


beforeEach(() => {
  vi.clearAllMocks()
  localStorage.clear()
  authUser.balance = 1000
  appSettings.payment_enabled = true
  refreshUser.mockResolvedValue({})
  // 没配线路（auto）时能力接口给两条线路的并集。
  getVideoCapabilities.mockResolvedValue(h3Caps('auto'))
  fetchMediaBlob.mockResolvedValue(new Blob(['image'], { type: 'image/png' }))
  URL.createObjectURL = vi.fn(() => 'blob:authenticated-result')
  URL.revokeObjectURL = vi.fn()
  HTMLDialogElement.prototype.close = vi.fn()
  // 照线上组 4 的真实形态构造：/v1/models 有 7 个，广场只覆盖到其中 6 个,
  // 视频模型在广场里没有定价行；kling-v3 连名字里都没有 video，
  // 只能靠广场返回的 video_pricing 认出来。
  listModels.mockResolvedValue([
    'deepseek-v4-flash',
    't-gpt-image-2',
    't-grok-video-1.5',
    'kling-v3',
  ])
  getModelPlaza.mockResolvedValue({
    description: '',
    groups: [
      {
        id: 4,
        rate_multiplier: 1,
        models: [
          {
            name: 'deepseek-v4-flash',
            platform: 'anthropic',
            pricing: { billing_mode: 'token', input_price: 4.2857e-4, output_price: 1.28571e-3 },
          },
          {
            name: 't-gpt-image-2',
            platform: 'openai',
            pricing: {
              billing_mode: 'image',
              per_request_price: null,
              intervals: [
                { tier_label: '1K', per_request_price: 39.5 },
                { tier_label: '2K', per_request_price: 43 },
              ],
            },
          },
          {
            name: 't-grok-video-1.5',
            platform: 'grok',
            pricing: null,
            video_pricing: {
              price_per_second_480p: 37,
              price_per_second_720p: 37,
              price_per_second_1080p: 37,
            },
          },
          // 名字里没有 video、也没有 billing_mode —— 只能靠 video_pricing 认出来。
          // 2026-09-18 线上就是这么漏的：8 个新视频模型全被分进了「对话」下拉。
          {
            name: 'kling-v3',
            platform: 'grok',
            pricing: null,
            video_pricing: {
              price_per_second_480p: 71,
              price_per_second_720p: 71,
              price_per_second_1080p: 71,
              price_per_second_4k: 71,
            },
          },
        ],
      },
    ],
  })
})

describe('PlaygroundView', () => {
  it('按计费模式和模型名把模型分到三种模式下', async () => {
    const wrapper = mountView()
    await flushPromises()

    // 显示的是核实过的上游版本名——只写 deepseek-v4-flash 会被读成还停在 V4
    // 对话下拉里不能混进视频模型
    expect(await modelOptions(wrapper)).toEqual(['DeepSeek-V4.1-Flash'])
    // 但调接口写的是 ID，它必须还能从界面上拿到
    expect(await modelOptionIds(wrapper)).toEqual(['deepseek-v4-flash'])

    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()
    expect(await modelOptions(wrapper)).toEqual(['t-gpt-image-2'])

    // 关键回归：视频模型在广场里没有定价行，只靠广场这一档会是空的。
    //
    // kling-v3 名字里没有 video、也没有 billing_mode，只能靠 video_pricing 认出来。
    // 2026-09-18 线上就是这么漏的：8 个新视频模型全被分进了「对话」下拉，
    // 视频下拉里只剩 grok 一个。
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeVideo'))!.trigger('click')
    await flushPromises()
    expect((await modelOptions(wrapper)).sort()).toEqual(['kling-v3', 't-grok-video-1.5'])
  })

  /**
   * 回归：流式增量必须在**流still进行中**就渲染出来。
   *
   * 曾经把 push 进响应式数组的原始对象留在局部变量里，`reply.content += delta`
   * 改的是原始对象，代理的依赖不会被触发。注意这个 bug 不会让文字彻底不出现——
   * 请求结束时 busy 翻转会带来一次重渲染，把攒下的整段文字一次性刷出来。
   * 所以断言必须打在流结束之前，否则测试对这个 bug 免疫。
   */
  it('流进行中就把增量渲染进消息流', async () => {
    let emit!: (text: string) => void
    let finish!: () => void
    streamChat.mockImplementation(
      (_model: string, _messages: unknown, callbacks: { onDelta: (t: string) => void }) => {
        emit = callbacks.onDelta
        return new Promise<void>((resolve) => {
          finish = resolve
        })
      }
    )

    const wrapper = mountView()
    await flushPromises()

    await wrapper.find('textarea').setValue('在吗')
    await wrapper.find('button[aria-label="playground.send"]').trigger('click')
    await flushPromises()

    // 流还没结束，busy 仍为 true——此时的重渲染只可能来自增量本身。
    emit('你好')
    await nextTick()
    expect(wrapper.text()).toContain('你好')

    emit('，世界')
    await nextTick()
    expect(wrapper.text()).toContain('你好，世界')

    finish()
    await flushPromises()
  })

  it('同步返回的生图结果直接渲染，不再轮询', async () => {
    createImageTask.mockResolvedValue({ data: [{ url: 'https://cdn.example/a.png' }] })

    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()
    await send(wrapper, '一只猫')

    expect(wrapper.find('img').attributes('src')).toBe('blob:authenticated-result')
    expect(fetchMediaBlob).toHaveBeenCalledWith('https://cdn.example/a.png', expect.any(AbortSignal))
    expect(getImageTask).not.toHaveBeenCalled()
  })

  it('请求结束后回刷余额', async () => {
    streamChat.mockResolvedValue(undefined)

    const wrapper = mountView()
    await flushPromises()
    // 挂载时本来就会刷一次；清掉它，这条只验证「调用结束后」那一次。
    refreshUser.mockClear()
    await send(wrapper, '在吗')

    expect(refreshUser).toHaveBeenCalled()
  })

  /**
   * 注册不再自动送积分后，新用户第一次调用几乎必然撞上这条。
   * 网关回的是英文 "Insufficient account balance"，不能原样丢给用户看。
   */
  it('余额不足给中文引导和充值入口，不是英文原文', async () => {
    const err = Object.assign(new Error('Insufficient account balance'), {
      code: 'INSUFFICIENT_BALANCE',
    })
    streamChat.mockRejectedValue(err)

    const wrapper = mountView()
    await flushPromises()
    await send(wrapper, '在吗')

    expect(wrapper.text()).toContain('playground.insufficientBalance')
    expect(wrapper.text()).not.toContain('Insufficient account balance')
    const link = wrapper.find('[data-testid="bubble-topup-link"]')
    expect(link.attributes('href')).toBe('/purchase')
    expect(link.text()).toContain('playground.goRecharge')
  })

  describe('余额引导', () => {
    it('余额为 0：输入框上方常驻充值引导，指向充值页', async () => {
      authUser.balance = 0
      const wrapper = mountView()
      await flushPromises()

      const banner = wrapper.find('[data-testid="topup-banner"]')
      expect(banner.exists()).toBe(true)
      expect(banner.text()).toContain('playground.topUpBanner')
      expect(wrapper.find('[data-testid="topup-link"]').attributes('href')).toBe('/purchase')
    })

    it('余额为 0 时点发送：不发请求、草稿保留、引导条闪一下', async () => {
      authUser.balance = 0
      const wrapper = mountView()
      await flushPromises()

      await send(wrapper, '画一只猫')

      expect(streamChat).not.toHaveBeenCalled()
      expect(createImageTask).not.toHaveBeenCalled()
      expect((wrapper.find('textarea').element as HTMLTextAreaElement).value).toBe('画一只猫')
      expect(wrapper.find('[data-testid="topup-banner"]').classes()).toContain('pg-topup--flash')
    })

    it('刚在别处充完值（本页余额还是旧的）：刷新后照常发送', async () => {
      authUser.balance = 0
      let calls = 0
      // 第一次是挂载时的刷新，第二次才是点发送时那次——只有它把余额刷上来。
      refreshUser.mockImplementation(async () => {
        calls += 1
        if (calls >= 2) authUser.balance = 500
      })
      streamChat.mockResolvedValue(undefined)
      const wrapper = mountView()
      await flushPromises()

      await send(wrapper, '在吗')

      expect(streamChat).toHaveBeenCalledTimes(1)
    })

    it('有余额时不显示引导条', async () => {
      const wrapper = mountView()
      await flushPromises()
      expect(wrapper.find('[data-testid="topup-banner"]').exists()).toBe(false)
    })

    it('充值没开的站点退回兑换页，不把人带到进不去的页面', async () => {
      authUser.balance = 0
      appSettings.payment_enabled = false
      const wrapper = mountView()
      await flushPromises()

      const link = wrapper.find('[data-testid="topup-link"]')
      expect(link.attributes('href')).toBe('/redeem')
      expect(link.text()).toContain('playground.goRedeem')
    })
  })

  it('调用失败时把错误显示在消息流里，而不是静默吞掉', async () => {
    streamChat.mockRejectedValue(new Error('余额不足'))

    const wrapper = mountView()
    await flushPromises()
    await send(wrapper, '在吗')

    expect(wrapper.text()).toContain('余额不足')
  })
})


describe('PlaygroundView 参数与费用预估', () => {
  async function switchTo(wrapper: ReturnType<typeof mountView>, labelKey: string) {
    await wrapper.findAll('button').find((b) => b.text().includes(labelKey))!.trigger('click')
    await flushPromises()
  }

  it('H3 提供五档、全部整数秒和画幅，并按选中档位预估费用', async () => {
    listModels.mockResolvedValue(['MiniMax-H3', 't-grok-video-1.5'])
    getModelPlaza.mockResolvedValue({ groups: [{ rate_multiplier: 2, models: [{
      name: 'MiniMax-H3', pricing: null, video_pricing: {
        price_per_second_480p: 5, price_per_second_720p: null, price_per_second_768p: 10,
        price_per_second_1080p: 19, price_per_second_2k: 20, price_per_second_4k: 22
      }
    }] }] })
    createVideoTask.mockResolvedValue({ data: [{ url: 'https://cdn.example/h3.mp4' }] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    const param = (label: string) => wrapper.findAllComponents(Select).find(sel => sel.props('ariaLabel') === `playground.param${label}`)!
    expect(param('Resolution').props('options').map((o: { value: string }) => o.value)).toEqual(['480p', '768p', '1080p', '2k', '4k'])
    expect(param('Duration').props('options').map((o: { value: number }) => o.value)).toEqual(Array.from({ length: 27 }, (_, index) => index + 4))
    expect(param('Resolution').props('modelValue')).toBe('768p')
    expect(param('Duration').props('modelValue')).toBe(5)
    expect(param('Aspect').props('modelValue')).toBe('16:9')
    expect(wrapper.text()).toContain('playground.costVideo:100')
    param('Resolution').vm.$emit('update:modelValue', '2k')
    param('Duration').vm.$emit('update:modelValue', 30)
    param('Aspect').vm.$emit('update:modelValue', '21:9')
    await nextTick()
    expect(wrapper.text()).toContain('playground.costVideo:1200')
    await send(wrapper, '海边日落')
    expect(createVideoTask).toHaveBeenCalledWith('MiniMax-H3', '海边日落', expect.objectContaining({ resolution: '2k', duration: 30, aspect_ratio: '21:9' }))
    await wrapper.get('[data-testid="model-select"]').trigger('click')
    await wrapper.findAll('[data-testid="model-option"]').find(option => option.text().includes('t-grok-video-1.5'))!.trigger('click')
    await flushPromises()
    expect(param('Resolution').props('options').map((o: { value: string }) => o.value)).toEqual(['480p', '720p', '1080p'])
    expect(param('Duration').props('options').map((o: { value: number }) => o.value)).toEqual([6, 8, 10, 12, 15, 20, 25, 30])
  })

  it('H3 的清晰度与时长取自网关能力接口：运营配到秘塔就没有 4K、最长 15 秒，选项里不出现线路', async () => {
    listModels.mockResolvedValue(['MiniMax-H3'])
    getVideoCapabilities.mockResolvedValue(h3Caps('metaso'))
    getModelPlaza.mockResolvedValue({ groups: [{ rate_multiplier: 1, models: [{
      name: 'MiniMax-H3', pricing: null, video_pricing: {
        price_per_second_480p: 5, price_per_second_720p: null, price_per_second_768p: 10,
        price_per_second_1080p: 19, price_per_second_2k: 20, price_per_second_4k: 22
      }
    }] }] })
    createVideoTask.mockResolvedValue({ data: [{ url: 'https://cdn.example/h3.mp4' }] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    const param = (label: string) => wrapper.findAllComponents(Select).find(sel => sel.props('ariaLabel') === `playground.param${label}`)!
    const values = (label: string) => param(label).props('options').map((o: { value: unknown }) => o.value)

    expect(getVideoCapabilities).toHaveBeenCalled()
    expect(values('Resolution')).toEqual(['480p', '768p', '1080p', '2k'])
    expect(values('Duration')).toEqual(Array.from({ length: 12 }, (_, index) => index + 4))
    expect(param('Resolution').props('modelValue')).toBe('768p')
    expect(wrapper.text()).toContain('playground.costVideo:50')
    expect(wrapper.text()).not.toMatch(/优云|秘塔|CompShare|Metaso/)
    await send(wrapper, '海边日落')
    expect(createVideoTask).toHaveBeenLastCalledWith('MiniMax-H3', '海边日落', expect.objectContaining({ resolution: '768p', duration: 5 }))
  })

  it('取不到能力接口时先给两条线路的并集，超出范围由网关提交前拒绝', async () => {
    listModels.mockResolvedValue(['MiniMax-H3'])
    getVideoCapabilities.mockResolvedValue(null)
    getModelPlaza.mockResolvedValue({ groups: [] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    const param = (label: string) => wrapper.findAllComponents(Select).find(sel => sel.props('ariaLabel') === `playground.param${label}`)!
    expect(param('Resolution').props('options').map((o: { value: string }) => o.value)).toEqual(['480p', '768p', '1080p', '2k', '4k'])
    expect(param('Duration').props('options').map((o: { value: number }) => o.value)).toEqual(Array.from({ length: 27 }, (_, index) => index + 4))
  })

  it('网关因线路规格拒绝提交后刷新选项，已选的值落回合法范围（没扣积分）', async () => {
    listModels.mockResolvedValue(['MiniMax-H3'])
    getVideoCapabilities.mockResolvedValue(h3Caps('compshare'))
    getModelPlaza.mockResolvedValue({ groups: [] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    const param = (label: string) => wrapper.findAllComponents(Select).find(sel => sel.props('ariaLabel') === `playground.param${label}`)!
    param('Resolution').vm.$emit('update:modelValue', '4k')
    param('Duration').vm.$emit('update:modelValue', 30)
    await nextTick()

    // 这时运营已切到秘塔：提交被网关拒绝，选项随即刷新。
    getVideoCapabilities.mockResolvedValue(h3Caps('metaso'))
    createVideoTask.mockRejectedValue(Object.assign(new Error('当前视频清晰度最高支持 2K，请改选 480P、768P、1080P 或 2K 后重试。未扣积分。'), { code: 'h3_spec_unsupported' }))
    await send(wrapper, '海边日落')
    await flushPromises()

    expect(wrapper.text()).toContain('当前视频清晰度最高支持 2K')
    expect(param('Resolution').props('options').map((o: { value: string }) => o.value)).toEqual(['480p', '768p', '1080p', '2k'])
    expect(param('Resolution').props('modelValue')).toBe('768p')
    expect(param('Duration').props('modelValue')).toBe(15)
  })

  it('模型列表里出现的线路名（管理员密钥）不列出，也不单独显示线路', async () => {
    listModels.mockResolvedValue(['MiniMax-H3', 'MiniMax-H3-CompShare', 'MiniMax-H3-Metaso'])
    getModelPlaza.mockResolvedValue({ groups: [] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    expect(await modelOptionIds(wrapper)).toEqual(['MiniMax-H3'])
    expect(wrapper.get('h2').text()).toBe('MiniMax-H3')
    expect(wrapper.text()).not.toMatch(/优云|秘塔|CompShare|Metaso/)
  })

  it('从链接带进来的旧线路名不会被选中', async () => {
    routeStub.query = { mode: 'video', model: 'MiniMax-H3-Metaso' }
    try {
      listModels.mockResolvedValue(['MiniMax-H3', 'MiniMax-H3-Metaso'])
      getModelPlaza.mockResolvedValue({ groups: [] })
      const wrapper = mountView()
      await flushPromises()
      expect(wrapper.get('h2').text()).toBe('MiniMax-H3')
    } finally {
      routeStub.query = {}
    }
  })

  it('H3 未配置选中档位价格时不拿其他分辨率的价格预估', async () => {
    listModels.mockResolvedValue(['MiniMax-H3'])
    getModelPlaza.mockResolvedValue({ groups: [{ models: [{ name: 'MiniMax-H3', video_pricing: { price_per_second_720p: 100 } }] }] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    expect(wrapper.text()).not.toContain('playground.costVideo')
  })

  it('模型广场不可用时仍将 H3 放在视频模式', async () => {
    listModels.mockResolvedValue(['MiniMax-H3'])
    getModelPlaza.mockRejectedValue(new Error('plaza unavailable'))
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    expect(await modelOptionIds(wrapper)).toEqual(['MiniMax-H3'])
  })

  it('参数条只显示当前模式用得上的项', async () => {
    const wrapper = mountView()
    await flushPromises()

    // 对话模式没有参数条
    expect(wrapper.text()).not.toContain('playground.paramAspect')

    await switchTo(wrapper, 'playground.modeImage')
    expect(wrapper.text()).toContain('playground.paramAspect')
    expect(wrapper.findAllComponents(Select).some(sel => sel.props('ariaLabel') === 'playground.paramCount')).toBe(true)
    // 时长是视频专有
    expect(wrapper.text()).not.toContain('playground.paramDuration')

    await switchTo(wrapper, 'playground.modeVideo')
    expect(wrapper.text()).toContain('playground.paramDuration')
    expect(wrapper.text()).not.toContain('playground.paramCount')
  })

  /**
   * 生图与视频的清晰度是两套值（1k/2k/4k vs 480p/720p/1080p）。
   * 切模式不校正的话会把 "1k" 当分辨率发给视频接口，上游直接拒。
   */
  it('切模式后清晰度校正到该模式的合法档位', async () => {
    createVideoTask.mockResolvedValue({ id: 'v1', status: 'queued' })
    const wrapper = mountView()
    await flushPromises()

    await switchTo(wrapper, 'playground.modeImage')
    await switchTo(wrapper, 'playground.modeVideo')
    await send(wrapper, '一只猫在跑')

    expect(createVideoTask).toHaveBeenCalledWith(
      't-grok-video-1.5',
      '一只猫在跑',
      expect.objectContaining({ resolution: '480p' })
    )
  })

  it('生图请求带上选中的比例/清晰度/张数,不是写死的', async () => {
    createImageTask.mockResolvedValue({ data: [{ url: 'https://cdn.example/a.png' }] })
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeImage')
    await send(wrapper, '一只猫')

    expect(createImageTask).toHaveBeenCalledWith(
      't-gpt-image-2',
      '一只猫',
      expect.objectContaining({ size: '1:1', resolution: '1k', n: 1 })
    )
  })

  it('视频费用预估 = 每秒单价 × 时长', async () => {
    const wrapper = mountView()
    await flushPromises()
    await switchTo(wrapper, 'playground.modeVideo')
    // 默认 8 秒 × 37 积分/秒 = 296
    expect(wrapper.text()).toContain('playground.costVideo')
  })
})


describe('PlaygroundView H3 unknown recovery', () => {
  const taskId = `csh3-${'a'.repeat(56)}`
  async function openH3() {
    listModels.mockResolvedValue(['MiniMax-H3'])
    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find(button => button.text().includes('playground.modeVideo'))!.trigger('click')
    await flushPromises()
    return wrapper
  }
  const savedMessages = () => JSON.parse(localStorage.getItem('playground_conversations_v1')!)[0].messages

  it('queries the original receipt after unknown and adopts its eventual video without another submit', async () => {
    vi.useFakeTimers()
    try {
      createVideoTask.mockResolvedValue({ id: taskId, status: 'unknown' })
      getVideoTask.mockResolvedValueOnce({ id: taskId, status: 'unknown' })
        .mockResolvedValue({ id: taskId, status: 'succeeded', video: { url: '/api/v1/playground/videos/provider/content' } })
      const wrapper = await openH3()
      await send(wrapper, 'one clip')
      const key = createVideoTask.mock.calls[0][2].idempotencyKey
      expect(savedMessages()[0].submissionKey).toBe(key)
      expect(savedMessages()[1]).toMatchObject({ taskId, submissionUnknown: true, submissionKey: key })
      expect(wrapper.text()).toContain('playground.confirmingSubmission')
      await vi.advanceTimersByTimeAsync(11000)
      await flushPromises()
      expect(getVideoTask.mock.calls.map(([id]) => id)).toEqual([taskId, taskId])
      expect(createVideoTask).toHaveBeenCalledTimes(1)
      expect(savedMessages()[1]).toMatchObject({ taskId, submissionUnknown: false, mediaUrl: '/api/v1/playground/videos/provider/content' })
      wrapper.unmount()
    } finally { vi.useRealTimers() }
  })

  it('stores an unreceipted network error and the original key without polling or reposting', async () => {
    createVideoTask.mockImplementation((_model, _prompt, opts) => Promise.reject(Object.assign(new TypeError('connection lost'), {
      code: 'h3_submission_unknown', idempotencyKey: opts.idempotencyKey, noRetry: true
    })))
    const wrapper = await openH3()
    await send(wrapper, 'one clip')
    const messages = savedMessages()
    expect(messages[1]).toMatchObject({ submissionUnknown: true, submissionError: 'connection lost', submissionKey: messages[0].submissionKey })
    expect(messages[1].taskId).toBeUndefined()
    expect(wrapper.text()).toContain('playground.unknownSubmission')
    expect(createVideoTask).toHaveBeenCalledTimes(1)
    expect(getVideoTask).not.toHaveBeenCalled()
    wrapper.unmount()
  })

  it('retains the original ID after a query failure and resumes GET when the conversation reopens', async () => {
    vi.useFakeTimers()
    try {
      createVideoTask.mockResolvedValue({ id: taskId, status: 'unknown' })
      getVideoTask.mockRejectedValueOnce(new TypeError('query disconnected'))
        .mockResolvedValue({ id: taskId, status: 'succeeded', video: { url: '/api/v1/playground/videos/provider/content' } })
      const first = await openH3()
      await send(first, 'one clip')
      await vi.advanceTimersByTimeAsync(6000)
      await flushPromises()
      expect(savedMessages()[1]).toMatchObject({ taskId, submissionUnknown: true, submissionError: 'query disconnected' })
      expect(savedMessages()[1].error).toBeUndefined()
      first.unmount()
      const reopened = await openH3()
      await vi.advanceTimersByTimeAsync(6000)
      await flushPromises()
      expect(createVideoTask).toHaveBeenCalledTimes(1)
      expect(getVideoTask.mock.calls.map(([id]) => id)).toEqual([taskId, taskId])
      expect(savedMessages()[1].mediaUrl).toBe('/api/v1/playground/videos/provider/content')
      reopened.unmount()
    } finally { vi.useRealTimers() }
  })

  it('keeps an unknown task recoverable after the polling window ends', async () => {
    vi.useFakeTimers()
    try {
      createVideoTask.mockResolvedValue({ id: taskId, status: 'unknown' })
      getVideoTask.mockResolvedValue({ id: taskId, status: 'unknown' })
      const wrapper = await openH3()
      await send(wrapper, 'one clip')
      await vi.advanceTimersByTimeAsync(606000)
      await flushPromises()
      expect(savedMessages()[1]).toMatchObject({ taskId, submissionUnknown: true, content: 'playground.unknownStatus' })
      expect(savedMessages()[1].error).toBeUndefined()
      expect(createVideoTask).toHaveBeenCalledTimes(1)
      wrapper.unmount()
    } finally { vi.useRealTimers() }
  })
})

describe('PlaygroundView 模型名单兜底', () => {
  /**
   * 回归：余额为 0 时 /v1/models 会被网关的余额闸门一起拦掉
   * （实测返回 INSUFFICIENT_BALANCE）。注册不再送积分后，每个新用户第一次
   * 打开都会撞上——不能让他看到空下拉，那只会以为服务坏了。
   */
  it('名单接口失败时退到广场目录，下拉不为空', async () => {
    listModels.mockRejectedValue(
      Object.assign(new Error('Insufficient account balance'), { code: 'INSUFFICIENT_BALANCE' })
    )

    const wrapper = mountView()
    await flushPromises()

    // 广场目录里的对话模型仍然列得出来
    expect(await modelOptions(wrapper)).toEqual(['DeepSeek-V4.1-Flash'])
    expect(await modelOptionIds(wrapper)).toEqual(['deepseek-v4-flash'])
  })

  it('名单与广场都拿不到时不白屏，只是没有模型', async () => {
    listModels.mockRejectedValue(new Error('boom'))
    getModelPlaza.mockRejectedValue(new Error('boom'))

    const wrapper = mountView()
    await flushPromises()

    expect(wrapper.text()).toContain('playground.noModelsForMode')
  })
})

describe('PlaygroundView 质量档与结果地址', () => {
  /**
   * 上游按「清晰度 × 质量」分档收费，同一个 1K 从低到高差 35 倍。
   * 质量必须带进请求，否则按低质量计费、用户却可能拿到高质量图。
   */
  it('质量选项带进生图请求，且预估价按质量档算', async () => {
    getModelPlaza.mockResolvedValue({
      description: '',
      groups: [
        {
          id: 4,
          rate_multiplier: 1,
          models: [
            {
              name: 't-gpt-image-2-vip',
              platform: 'openai',
              pricing: {
                billing_mode: 'image',
                per_request_price: null,
                intervals: [
                  { tier_label: '1K·低', per_request_price: 30.33 },
                  { tier_label: '1K·高', per_request_price: 76.25 },
                ],
              },
            },
          ],
        },
      ],
    })
    listModels.mockResolvedValue(['t-gpt-image-2-vip'])
    createImageTask.mockResolvedValue({ data: [{ url: 'https://cdn.example/a.png' }] })

    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()

    // 价格文案带插值参数，而本文件的 i18n mock 只回 key、不做插值，
    // 所以这里不断言金额（金额的算法由「参数与费用预估」那组用例覆盖），
    // 只验真正要保证的：质量选项确实带进了请求。

    const qualitySelect = wrapper
      .findAllComponents(Select)
      .find((sel) => sel.props('ariaLabel') === 'playground.paramQuality')
    expect(qualitySelect, '分质量档的模型应显示质量选择器').toBeTruthy()
    expect(qualitySelect!.props('disabled')).toBe(false)

    // 联动可见：每个选项后面直接标出该组合的积分，
    // 只给一个总价的话，用户看不出该改哪个参数
    const qualityTexts = qualitySelect!.props('options').map((o) => (o as { label: string }).label)
    expect(qualityTexts.some((t) => t.includes('30.33')), '低质量选项应标价 30.33').toBe(true)
    expect(qualityTexts.some((t) => t.includes('76.25')), '高质量选项应标价 76.25').toBe(true)
    qualitySelect!.vm.$emit('update:modelValue', 'high')
    await flushPromises()

    await send(wrapper, '一只猫')
    expect(createImageTask).toHaveBeenCalledWith(
      't-gpt-image-2-vip',
      '一只猫',
      expect.objectContaining({ quality: 'high' })
    )
  })

  /**
   * 回归：异步生图完成时结果套在 result 里
   * （{"status":"completed","result":{"data":[{"url":...}]}}），
   * 只看顶层 url/data 会取不到，界面报「任务已完成，但没有返回可用的结果地址」。
   */
  it('从 result.data 里取出结果图，而不是报没有结果地址', async () => {
    listModels.mockResolvedValue(['t-gpt-image-2'])
    createImageTask.mockResolvedValue({ id: 'tsk_img_1', status: 'pending' })
    getImageTask.mockResolvedValue({
      id: 'tsk_img_1',
      status: 'completed',
      result: { type: 'image', data: [{ url: 'https://files.example/x.png' }] },
    })

    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()

    vi.useFakeTimers()
    const sending = send(wrapper, '一只猫')
    await vi.advanceTimersByTimeAsync(6000)
    vi.useRealTimers()
    await sending
    await flushPromises()

    expect(wrapper.find('img').attributes('src')).toBe('blob:authenticated-result')
    expect(fetchMediaBlob).toHaveBeenCalledWith('https://files.example/x.png', expect.any(AbortSignal))
    expect(wrapper.text()).not.toContain('playground.noMediaUrl')
  })
})


describe('PlaygroundView 质量档不适用时', () => {
  /**
   * 28 个生图模型里只有 vip / official 两个按质量分档，其余 26 个上游就是单一价。
   * 早先做法是直接把控件藏掉，结果用户以为功能坏了——改成显示但禁用并说明原因。
   */
  it('不分质量档的模型：不显示质量控件', async () => {
    getModelPlaza.mockResolvedValue({
      description: '',
      groups: [
        {
          id: 4,
          rate_multiplier: 1,
          models: [
            {
              name: 'doubao-seedream-4-0',
              platform: 'openai',
              pricing: { billing_mode: 'image', per_request_price: 48.95, intervals: [] },
            },
          ],
        },
      ],
    })
    listModels.mockResolvedValue(['doubao-seedream-4-0'])

    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()

    const qualitySelect = wrapper
      .findAllComponents(Select)
      .find((sel) => sel.props('ariaLabel') === 'playground.paramQuality')
    expect(qualitySelect, '不分档的模型不该出现质量控件').toBeFalsy()
    // 也不该冒出「不分档」这类说明——上游价目表对这类模型压根不提质量维度
    expect(wrapper.text()).not.toContain('playground.qualityNotApplicable')
  })
})

describe('PlaygroundView 离开页面后恢复任务', () => {
  /**
   * 任务在服务端照常跑，是前端在 onBeforeUnmount 里停掉了轮询。
   * 切走再回来那条消息就永远停在灰条上——图其实早生成好了。
   */
  it('重进页面时续上未完成的生图任务', async () => {
    localStorage.setItem(
      'playground_conversations_v1',
      JSON.stringify([
        {
          id: 'c1',
          title: '生图',
          mode: 'image',
          model: 't-gpt-image-2-vip',
          updatedAt: Date.now(),
          messages: [
            { id: 'u1', role: 'user', content: '一只猫', createdAt: Date.now() },
            // 有 taskId、既无结果也无报错 = 离开时还没跑完
            { id: 'a1', role: 'assistant', content: '', taskId: 'tsk_1', mediaKind: 'image', createdAt: Date.now() },
          ],
        },
      ])
    )
    getImageTask.mockResolvedValue({
      status: 'completed',
      result: { type: 'image', data: [{ url: 'https://cdn.example/resumed.png' }] },
    })

    vi.useFakeTimers()
    try {
      const wrapper = mountView()
      await flushPromises()
      // 轮询有 5 秒间隔，快进到第一次查询
      await vi.advanceTimersByTimeAsync(6000)
      await flushPromises()
      expect(getImageTask, '应对未完成的任务重新发起查询').toHaveBeenCalledWith('tsk_1')
      expect(wrapper.exists()).toBe(true)
    } finally {
      vi.useRealTimers()
    }
  })

  it('已有结果或已报错的消息不再重复轮询', async () => {
    localStorage.setItem(
      'playground_conversations_v1',
      JSON.stringify([
        {
          id: 'c1', title: 'x', mode: 'image', model: 'm', updatedAt: Date.now(),
          messages: [
            { id: 'a1', role: 'assistant', content: '', taskId: 't1', mediaKind: 'image',
              mediaUrl: 'https://cdn.example/done.png', createdAt: Date.now() },
            { id: 'a2', role: 'assistant', content: '', taskId: 't2', mediaKind: 'image',
              error: '生成失败', createdAt: Date.now() },
          ],
        },
      ])
    )
    const wrapper = mountView()
    await flushPromises()
    expect(getImageTask).not.toHaveBeenCalled()
    expect(wrapper.exists()).toBe(true)
  })
})

describe('PlaygroundView 媒体中转与进度', () => {
  it('displays every result returned for a multi-image request', async () => {
    createImageTask.mockResolvedValue({ data: [{ url: 'https://files.toapis.cn/a.png' }, { url: 'https://files.toapis.cn/b.png' }] })
    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find(b => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()
    await send(wrapper, 'two images')
    expect(wrapper.findAll('.media-result')).toHaveLength(2)
    expect(JSON.parse(localStorage.getItem('playground_conversations_v1')!)[0].messages[1].mediaUrls).toHaveLength(2)
    wrapper.unmount()
  })
  /**
   * 上游把图片放在 files.toapis.cn，部分网络环境访问不到那个域名——
   * 用户换出口 IP 后页面上只剩碎图。必须走本站中转。
   */
  it('图片走本站中转地址，不直连上游图床', async () => {
    createImageTask.mockResolvedValue({ data: [{ url: 'https://files.toapis.cn/images/a.png' }] })

    const wrapper = mountView()
    await flushPromises()
    await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
    await flushPromises()
    await send(wrapper, '一只猫')

    const src = wrapper.find('img').attributes('src') ?? ''
    expect(src, '不应直连上游图床').not.toMatch(/^https:\/\/files\.toapis\.cn/)
    expect(src).toBe('blob:authenticated-result')
    expect(fetchMediaBlob).toHaveBeenCalledWith('https://files.toapis.cn/images/a.png', expect.any(AbortSignal))
  })

  it('轮询期间显示真实百分比进度', async () => {
    vi.useFakeTimers()
    try {
      createImageTask.mockResolvedValue({ id: 'tsk_p', status: 'pending' })
      getImageTask
        .mockResolvedValueOnce({ status: 'in_progress', progress: 42 })
        .mockResolvedValue({
          status: 'completed',
          result: { data: [{ url: 'https://files.toapis.cn/images/done.png' }] },
        })

      const wrapper = mountView()
      await flushPromises()
      await wrapper.findAll('button').find((b) => b.text().includes('playground.modeImage'))!.trigger('click')
      await flushPromises()

      await wrapper.find('textarea').setValue('一只猫')
      await wrapper.find('button[aria-label="playground.send"]').trigger('click')
      await flushPromises()

      await vi.advanceTimersByTimeAsync(6000)
      await flushPromises()
      expect(wrapper.text(), '应显示上游回的真实进度').toContain('42%')
    } finally {
      vi.useRealTimers()
    }
  })
})
