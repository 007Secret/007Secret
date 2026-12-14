import { createRouter, createWebHistory } from 'vue-router'
import HomeView from '../views/HomeView.vue'
import ViewSecret from '../views/ViewSecret.vue'

const router = createRouter({
  history: createWebHistory(),
  routes: [
    {
      path: '/',
      name: 'home',
      component: HomeView
    },
    {
      path: '/s/:key',
      name: 'view',
      component: ViewSecret,
      props: true
    },
    {
      path: '/:pathMatch(.*)*',
      redirect: '/'
    }
  ]
})

// 仅在开发模式下输出路由导航日志，避免生产环境在控制台泄露 /s/<key>
if (import.meta.env.DEV) {
  router.beforeEach((to) => {
    console.log('[Router Debug] Navigation to:', to.fullPath)
    console.log('[Router Debug] Route params:', to.params)
    console.log('[Router Debug] Matched routes:', to.matched.map(r => r.path))
    return true
  })
}

export default router