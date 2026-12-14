import type { SettingsSearch } from "@/routes/_protected/organization/$organizationId/settings"

// The audit log table and its CSV export both start at local midnight N days
// ago, so the export holds exactly the rows the table shows.
export function rangeToFrom(
  range: SettingsSearch["range"]
): string | undefined {
  if (range === "all") return undefined
  const days = { "7d": 7, "30d": 30, "90d": 90 }[range ?? "7d"]
  const d = new Date()
  d.setDate(d.getDate() - days)
  d.setHours(0, 0, 0, 0)
  return d.toISOString()
}
