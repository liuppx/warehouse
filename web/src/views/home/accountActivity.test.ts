import { describe, expect, it } from 'vitest'
import { matchesActivity } from './accountActivity'

describe('admin activity filters', () => {
  const now = Date.parse('2026-12-31T00:00:00Z')
  it('keeps unknown history out of the inactive cohorts', () => {
    for (const last_activity_at of [undefined, '', 'invalid']) {
      expect(matchesActivity({ last_activity_at }, 'unknown', now)).toBe(true)
      expect(matchesActivity({ last_activity_at }, '90', now)).toBe(false)
      expect(matchesActivity({ last_activity_at }, '180', now)).toBe(false)
    }
  })
  it('uses complete elapsed days including the threshold', () => {
    const item = { last_activity_at: new Date(now - 90 * 86400000).toISOString() }
    expect(matchesActivity(item, '90', now)).toBe(true)
    expect(matchesActivity(item, '90', now - 1)).toBe(false)
    expect(matchesActivity(item, '180', now)).toBe(false)
  })
})
