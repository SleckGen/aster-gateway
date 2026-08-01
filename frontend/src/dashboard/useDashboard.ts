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
        const message = error instanceof ApiError ? error.message : '概览数据加载失败'
        setState((current) => ({
          ...current,
          loading: false,
          refreshing: false,
          error: message,
        }))
      })
    return () => controller.abort()
  }, [token, refreshVersion])

  return { ...state, refresh }
}
