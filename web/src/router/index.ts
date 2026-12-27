export const routes = [
  {
    path: '/share/:token/:subpath*',
    name: 'public-share',
    component: () => import('@/views/share/PublicDirectoryShare.vue')
  },
  {
    path: '/authorize',
    name: 'integration-authorization',
    component: () => import('@/views/integrations/AuthorizationRequest.vue')
  },
  {
    path: '/',
    component: () => import('@/components/layout/AppLayout.vue'),
    children: [
      {
        path: '',
        name: 'home',
        component: () => import('@/views/home/Index.vue')
      }
    ]
  }
]
