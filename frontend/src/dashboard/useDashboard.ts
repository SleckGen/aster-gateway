import { useCallback, useEffect, useRef, useState } from 'react'
import { ApiError, loadDashboard } from '../api/client'
import type { DashboardSnapshot } from '../api/types'

type DashboardState = {
  snapshot: DashboardSnapshot | null
  loading: boolean
  refreshing: boolean
  error: string | null
}

export type DashboardController = DashboardState & {
  refresh: () => void
}

function dashboardErrorMessage(error: unknown): string {
  if (!(error instanceof ApiError)) {
    return '概览数据暂时无法加载，请稍后重试'
  }
  if (error.status === 403 || error.code === 'forbidden') {
    return '当前账号没有查看运行概览的权限'
  }
  if (error.status === 429) {
    return '概览刷新过于频繁，请稍后重试'
  }
  if (error.status === 0 || error.code === 'network_error') {
    return '无法连接到 Aster Gateway，请检查服务状态'
  }
  return '概览数据暂时无法加载，请稍后重试'
}

export function useDashboard(token: string, onUnauthorized: () => void): DashboardController {
  const [state, setState] = useState<DashboardState>({
    snapshot: null,
    loading: true,
    refreshing: false,
    error: null,
  })
  const [refreshVersion, setRefreshVersion] = useState(0)
  const unauthorizedRef = useRef(onUnauthorized)
  unauthorizedRef.current = onUnauthorized

  const refresh = useCallback(() => {
    setRefreshVersion((version) => version + 1)
  }, [])

  useEffect(() => {
    const interval = window.setInterval(refresh, 30_000)
    return () => window.clearInterval(interval)
  }, [refresh])

  useEffect(() => {
    const controller = new AbortController()
    setState((current) => ({
      ...current,
      loading: current.snapshot === null,
      refreshing: current.snapshot !== null,
      error: null,
    }))
    void loadDashboard(token, controller.signal)
      .then((snapshot) => {
        setState({ snapshot, loading: false, refreshing: false, error: null })
      })
      .catch((error: unknown) => {
        if (error instanceof DOMException && error.name === 'AbortError') {
          return
        }
        if (error instanceof ApiError && error.status === 401) {
          unauthorizedRef.current()
          return
        }
        setState((current) => ({
          ...current,
          loading: false,
          refreshing: false,
          error: dashboardErrorMessage(error),
        }))
      })
    return () => controller.abort()
  }, [token, refreshVersion])

  return { ...state, refresh }
}
