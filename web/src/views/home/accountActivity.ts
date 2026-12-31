export type ActivityFilter = 'all' | 'unknown' | '90' | '180'

export function matchesActivity(item: { last_activity_at?: string }, filter: ActivityFilter, now = Date.now()): boolean {
  if (filter === 'all') return true
  const last = Date.parse(item.last_activity_at || '')
  if (filter === 'unknown') return !Number.isFinite(last)
  return Number.isFinite(last) && now - last >= Number(filter) * 86400000
}
