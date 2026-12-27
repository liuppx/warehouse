export function buildPublicShareURL(
  origin: string,
  share: { token: string; isDir: boolean; name: string }
): string {
  const token = encodeURIComponent(share.token)
  const path = share.isDir
    ? `/share/${token}`
    : `/api/v1/public/share/${token}/${encodeURIComponent(share.name)}`
  return new URL(path, origin).toString()
}

// The share API returns decoded paths. Only WebDAV requests should encode them.
export function shareAssetDirectory(path: string, isDir: boolean): string {
  const parts = path.split('/').filter(Boolean)
  if (!isDir) parts.pop()
  return parts.length ? '/' + parts.join('/') + '/' : '/'
}

export function receivedFileDirectory(file: string, root: string): string | null {
  const prefix = shareAssetDirectory(root, true)
  if (!file.startsWith(prefix)) return null
  return shareAssetDirectory(file.slice(prefix.length), false)
}

// Vue Router already decoded the URL. Decoding again would change literal names
// such as "%2F". A repeated path parameter is ambiguous, so reject it.
export function publicDirectoryPath(
  raw: string | (string | null)[] | null | undefined,
  subpath?: string | string[]
): string | null {
  if (subpath?.length) {
    if (raw !== undefined) return null
    raw = Array.isArray(subpath) ? subpath.join('/') : subpath
  }
  if (!raw) return ''
  if (typeof raw !== 'string' || raw.startsWith('/') || raw.includes('\\') || raw.includes('\0')) return null
  const parts = raw.split('/').filter(Boolean)
  if (parts.some(part => part === '.' || part === '..')) return null
  return parts.join('/')
}
