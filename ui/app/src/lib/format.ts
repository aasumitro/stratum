export function slugify(value: string): string {
  return value
    .toLowerCase()
    .replace(/\s+/g, "-")
    .replace(/[^a-z0-9-]/g, "")
    .slice(0, 63)
}

export function capitalize(value: string): string {
  return value.charAt(0).toUpperCase() + value.slice(1)
}

export function initials(name: string): string {
  return name
    .split(" ")
    .map((w) => w[0])
    .join("")
    .slice(0, 2)
    .toUpperCase()
}

// formatMoney matches the backend's formatting convention:
// USD (and other 2-decimal currencies) store amount_cents/100; IDR has no
// minor unit here, so it renders the raw integer.
export function formatMoney(amountCents: number, currency: string): string {
  if (currency.toUpperCase() === "IDR") {
    return `Rp${amountCents.toLocaleString("id-ID")}`
  }
  return `$${(amountCents / 100).toLocaleString("en-US", { minimumFractionDigits: 2 })}`
}

export function timeAgo(dateStr: string): string {
  const ms = Date.now() - new Date(dateStr).getTime()
  const mins = Math.floor(ms / 60000)
  if (mins < 60) return `${mins}m ago`
  const hrs = Math.floor(mins / 60)
  if (hrs < 24) return `${hrs}h ago`
  return `${Math.floor(hrs / 24)}d ago`
}

export function formatDate(value?: string | Date): string {
  if (!value) return "—"
  return new Date(value).toLocaleDateString(undefined, {
    year: "numeric",
    month: "short",
    day: "numeric",
  })
}

export function daysLeft(iso?: string): number | null {
  if (!iso) return null
  const ms = new Date(iso).getTime() - Date.now()
  return ms > 0 ? Math.ceil(ms / 86_400_000) : 0
}

const OS_PATTERNS: [RegExp, string][] = [
  [/iphone|ipad/i, "iOS"],
  [/android/i, "Android"],
  [/mac os x/i, "macOS"],
  [/windows/i, "Windows"],
  [/linux/i, "Linux"],
]

const BROWSER_PATTERNS: [RegExp, string][] = [
  [/edg\//i, "Edge"],
  [/chrome\//i, "Chrome"],
  [/firefox\//i, "Firefox"],
  [/safari\//i, "Safari"],
]

// Raw user-agent strings are long and near-identical across a device's own
// sessions/requests — reduce to "Browser · OS" for scanability, falling
// back to the raw string (truncated by the caller) when nothing matches.
export function describeDevice(userAgent: string): {
  label: string
  isMobile: boolean
} {
  const os = OS_PATTERNS.find(([re]) => re.test(userAgent))?.[1]
  const browser = BROWSER_PATTERNS.find(([re]) => re.test(userAgent))?.[1]
  const isMobile = os === "iOS" || os === "Android"
  if (browser && os) return { label: `${browser} · ${os}`, isMobile }
  if (os) return { label: os, isMobile }
  return { label: userAgent || "—", isMobile }
}
