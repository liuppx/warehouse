import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'

import {
  ENCRYPTED_DIRECTORY_MARKER,
  buildEncryptedDirectoryMetadata,
  buildEncryptedDirectoryMetadataPath,
  buildEncryptedDirectoryPasswordContext,
  getEncryptedDirectoryPassword,
  isEncryptedDirectoryMetadataFileName,
  isPathInsideEncryptedRoot,
  normalizeDirectoryPath,
  normalizeDirectoryRoot,
  removeEncryptedRootsForDeletedPath,
  restoredDirectoryRoot,
  resolveEncryptedRoot,
  setEncryptedDirectoryPassword
} from '@/utils/encryptedDirectory'

class SessionStorageMock {
  private store = new Map<string, string>()

  getItem(key: string): string | null {
    return this.store.has(key) ? this.store.get(key)! : null
  }

  setItem(key: string, value: string): void {
    this.store.set(key, value)
  }

  removeItem(key: string): void {
    this.store.delete(key)
  }

  clear(): void {
    this.store.clear()
  }
}

describe('encryptedDirectory helpers', () => {
  const originalSessionStorage = globalThis.sessionStorage

  beforeEach(() => {
    vi.stubGlobal('sessionStorage', new SessionStorageMock())
  })

  afterEach(() => {
    vi.unstubAllGlobals()
    if (originalSessionStorage) {
      vi.stubGlobal('sessionStorage', originalSessionStorage)
    }
  })

  it('normalizes directory paths consistently', () => {
    expect(normalizeDirectoryPath('docs')).toBe('/docs/')
    expect(normalizeDirectoryPath('/docs//nested///')).toBe('/docs/nested/')
    expect(normalizeDirectoryPath('\\docs\\nested\\')).toBe('/docs/nested/')
    expect(normalizeDirectoryPath('/')).toBe('/')
  })

  it('normalizes directory roots without trailing slash', () => {
    expect(normalizeDirectoryRoot('docs')).toBe('/docs')
    expect(normalizeDirectoryRoot('/docs//nested///')).toBe('/docs/nested')
    expect(normalizeDirectoryRoot('/')).toBe('/')
  })

  it('locates the restored marker under the successful name in the original parent', () => {
    expect(restoredDirectoryRoot('personal/旧目录/', '')).toBe('/personal/旧目录')
    expect(restoredDirectoryRoot('/personal/a/旧目录/', '恢复 #1')).toBe('/personal/a/恢复 #1')
    expect(restoredDirectoryRoot('/archive', 'restored')).toBe('/restored')
  })

  it('keeps the wallet context across restores and supports legacy markers', () => {
    for (const source of ['wallet', 'wallet+password'] as const) {
      const marker = buildEncryptedDirectoryMetadata('aes-256-gcm', source, '/personal/旧目录/')
      expect(marker.passwordContext).toBe('/personal/旧目录')
      expect(buildEncryptedDirectoryPasswordContext('/personal/new', marker.passwordContext)).toBe('/personal/旧目录')
    }
    expect(buildEncryptedDirectoryMetadata('aes-256-gcm', 'manual', '/private')).not.toHaveProperty('passwordContext')
    expect(buildEncryptedDirectoryPasswordContext('personal/legacy/')).toBe('/personal/legacy')
    expect(() => buildEncryptedDirectoryPasswordContext('/personal/new', '')).toThrow()
    expect(() => buildEncryptedDirectoryPasswordContext('/personal/new', 'relative')).toThrow()
  })

  it('builds encrypted metadata and metadata file path', () => {
    const metadata = buildEncryptedDirectoryMetadata('aes-256-gcm')

    expect(metadata.version).toBe(1)
    expect(metadata.encrypted).toBe(true)
    expect(metadata.cipherSuite).toBe('aes-256-gcm')
    expect(metadata.passwordSource).toBe('wallet')
    expect(new Date(metadata.createdAt).toString()).not.toBe('Invalid Date')

    expect(buildEncryptedDirectoryMetadataPath('/secure')).toBe(`/secure/${ENCRYPTED_DIRECTORY_MARKER}`)
    expect(buildEncryptedDirectoryMetadataPath('/')).toBe(`/${ENCRYPTED_DIRECTORY_MARKER}`)
  })

  it('identifies metadata filenames and encrypted root membership', () => {
    expect(isEncryptedDirectoryMetadataFileName(ENCRYPTED_DIRECTORY_MARKER)).toBe(true)
    expect(isEncryptedDirectoryMetadataFileName('notes.txt')).toBe(false)

    expect(isPathInsideEncryptedRoot('/secure/file.txt', '/secure')).toBe(true)
    expect(isPathInsideEncryptedRoot('/secure/nested/file.txt', '/secure')).toBe(true)
    expect(isPathInsideEncryptedRoot('/plain/file.txt', '/secure')).toBe(false)
    expect(isPathInsideEncryptedRoot('/secure-v2/file.txt', '/secure')).toBe(false)
    expect(isPathInsideEncryptedRoot('/anything', '/')).toBe(true)
  })

  it('resolves the nearest encrypted root for nested paths', () => {
    const roots = ['/', '/secure', '/secure/nested', '/archive']

    expect(resolveEncryptedRoot('/secure/nested/file.txt', roots)).toBe('/secure/nested')
    expect(resolveEncryptedRoot('/secure/other/file.txt', roots)).toBe('/secure')
    expect(resolveEncryptedRoot('/archive/file.txt', roots)).toBe('/archive')
    expect(resolveEncryptedRoot('/secure-v2/file.txt', ['/secure', '/archive'])).toBeNull()
    expect(resolveEncryptedRoot('/unknown/file.txt', ['/secure', '/archive'])).toBeNull()
  })

  it('removes encrypted roots covered by a deleted directory', () => {
    const roots = ['/secure', '/secure/nested', '/archive', '/secure']

    expect(removeEncryptedRootsForDeletedPath(roots, '/secure')).toEqual(['/archive'])
    expect(resolveEncryptedRoot('/secure/file.txt', removeEncryptedRootsForDeletedPath(roots, '/secure'))).toBeNull()
    expect(removeEncryptedRootsForDeletedPath(roots, '/')).toEqual([])
  })

  it('keeps sibling encrypted roots when removing a deleted directory', () => {
    const roots = ['/secure', '/secure-v2', '/archive/secure']

    expect(removeEncryptedRootsForDeletedPath(roots, '/secure')).toEqual(['/secure-v2', '/archive/secure'])
  })

  it('caches encrypted directory passwords by normalized root', () => {
    setEncryptedDirectoryPassword('/secure/', 'pass-1')
    expect(getEncryptedDirectoryPassword('/secure')).toBe('pass-1')
    expect(getEncryptedDirectoryPassword('/secure/')).toBe('pass-1')

    setEncryptedDirectoryPassword('/secure', '')
    expect(getEncryptedDirectoryPassword('/secure')).toBe('')
  })
})
