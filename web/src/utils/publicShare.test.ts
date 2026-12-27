import { describe, expect, it } from 'vitest'
import { createMemoryHistory, createRouter } from 'vue-router'
import { routes } from '@/router'
import { buildPublicShareURL, publicDirectoryPath, receivedFileDirectory, shareAssetDirectory } from './publicShare'

describe('buildPublicShareURL', () => {
  it('uses the frontend origin for directory browser pages', () => {
    expect(buildPublicShareURL('http://localhost:5125', {
      token: 'abc-123',
      isDir: true,
      name: '资料'
    })).toBe('http://localhost:5125/share/abc-123')
  })

  it('opens files through the frontend API proxy with an encoded filename', () => {
    expect(buildPublicShareURL('http://localhost:5125', {
      token: 'abc-123',
      isDir: false,
      name: '季度 报告.pdf'
    })).toBe('http://localhost:5125/api/v1/public/share/abc-123/%E5%AD%A3%E5%BA%A6%20%E6%8A%A5%E5%91%8A.pdf')
  })
})

describe('share location', () => {
  it.each([
    ['/personal/public_community/package', true, '/personal/public_community/package/'],
    ['/personal/public_community/package/router.tar.gz', false, '/personal/public_community/package/'],
    ['services//报表/2026/', true, '/services/报表/2026/'],
    ['/apps/工作 #1+%2F/file.txt', false, '/apps/工作 #1+%2F/'],
    ['/personal', true, '/personal/'],
    ['/file.txt', false, '/']
  ] as const)('opens %s in the correct directory', (path, isDir, expected) => {
    expect(shareAssetDirectory(path, isDir)).toBe(expected)
  })

  it('locates re-shared files relative to the received directory only', () => {
    const root = '/personal/public_community/package'
    expect(receivedFileDirectory(root + '/a.txt', root)).toBe('/')
    expect(receivedFileDirectory(root + '/子目录/a.txt', root + '/')).toBe('/子目录/')
    expect(receivedFileDirectory(root + '-old/a.txt', root)).toBeNull()
  })
})

describe('public directory navigation', () => {
  const router = createRouter({ history: createMemoryHistory(), routes })
  function pathFor(url: string) {
    const { query, params } = router.resolve(url)
    return publicDirectoryPath(query.path, params.subpath)
  }

  it('keeps the original root URL and accepts nested links', () => {
    expect(pathFor('/share/abc')).toBe('')
    expect(pathFor('/share/abc?path=')).toBe('')
    expect(pathFor('/share/abc?path=文档/2026/')).toBe('文档/2026')
    expect(pathFor('/share/abc/文档/2026')).toBe('文档/2026')
    expect(router.resolve({ name: 'public-share', params: { token: 'abc', subpath: [] } }).href).toBe('/share/abc')
  })

  it('round-trips special characters without decoding twice', () => {
    const path = '文档/2026 + A&B #?%2F'
    const url = router.resolve({ name: 'public-share', params: { token: 'abc' }, query: { path } })
    expect(pathFor(url.href)).toBe(path)
    expect(pathFor('/share/abc/文档/2026%20%2B%20A%26B%20%23%3F%252F')).toBe(path)
  })

  it.each(['?path=../other', '?path=a%2F..%2Fb', '?path=/outside', '?path=a%5Cb',
    '?path=a&path=b', '/a?path=b', '/a/%2e%2e/b', '?path=%00'])('rejects invalid or ambiguous paths %s', suffix => {
    expect(pathFor('/share/abc' + suffix)).toBeNull()
  })
})
