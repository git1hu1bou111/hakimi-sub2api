import { afterEach, describe, expect, it, vi } from 'vitest'
import { apiClient } from '../client'
import { getMatrix, repeatedArrayParamsSerializer } from '../channelMonitorV2'

afterEach(() => vi.restoreAllMocks())

describe('channel monitor V2 query serialization', () => {
  it('uses repeated keys without bracket suffixes for array filters', () => {
    const query = repeatedArrayParamsSerializer({
      range: '90m',
      platform: ['openai', 'grok'],
      group_id: [1, 2],
      model: undefined,
      group_by: 'platform_group_model',
    })

    expect(query).toBe('range=90m&platform=openai&platform=grok&group_id=1&group_id=2&group_by=platform_group_model')
    expect(query).not.toContain('%5B%5D')
  })

  it('opts the public V3 90m matrix into trailing minute buckets', async () => {
    const get = vi.spyOn(apiClient, 'get').mockResolvedValue({ data: { items: [] } })
    await getMatrix({ range: '90m', platforms: [], groupIds: [], models: [] }, 'platform_group', false, undefined, true)
    expect(get).toHaveBeenCalledWith('/channel-monitor-v2/matrix', expect.objectContaining({
      params: expect.objectContaining({ range: '90m', group_by: 'platform_group', trailing_minutes: true }),
    }))
    expect(get.mock.calls[0][1]?.params).not.toHaveProperty('answer_buckets')
  })

  it('requests answer counts for the displayed matrix independently of trailing minutes', async () => {
    const get = vi.spyOn(apiClient, 'get').mockResolvedValue({ data: { items: [] } })
    await getMatrix({ range: '7d', platforms: [], groupIds: [], models: [] }, 'platform_group', false, undefined, false, true)
    expect(get.mock.calls[0][1]?.params).toMatchObject({ range: '7d', group_by: 'platform_group', answer_buckets: true })
    expect(get.mock.calls[0][1]?.params).not.toHaveProperty('trailing_minutes')
  })

  it('sends the matrix grouping with the shared filters', async () => {
    const get = vi.spyOn(apiClient, 'get').mockResolvedValue({
      data: { coverage: {}, group_by: 'platform_group', items: [] },
    })

    await getMatrix({ range: '24h', platforms: ['openai'], groupIds: [7], models: [] }, 'platform_group', true)

    expect(get).toHaveBeenCalledWith('/admin/channel-monitor-v2/matrix', expect.objectContaining({
      params: {
        range: '24h',
        platform: ['openai'],
        group_id: [7],
        model: undefined,
        group_by: 'platform_group',
      },
    }))
  })
})
