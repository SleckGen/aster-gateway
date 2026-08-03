import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ApiError,
  listApiTokens,
  listAuditEvents,
  listUsage,
  listUsers,
  type AuditEventQuery,
  type UsageQuery,
} from '../api/client'
import type { ApiToken, AuditEvent, UsageRecord, User } from '../api/types'

export type UsageFilters = Required<Pick<UsageQuery, 'userID' | 'apiTokenID' | 'limit'>>
export type AuditFilters = Required<Pick<AuditEventQuery, 'action' | 'outcome' | 'actorUserID' | 'apiTokenID' | 'limit'>>

type ActivityState = {
  users: User[]
  apiTokens: ApiToken[]
  usage: UsageRecord[]
  auditEvents: AuditEvent[]
  usageFilters: UsageFilters
  auditFilters: AuditFilters
  loading: boolean
  refreshing: boolean
  error: string | null
  fetchedAt: Date | null
}

export type ActivityLogsController = ActivityState & {
  refresh: () => void
  setUsageFilters: (filters: UsageFilters) => void
  setAuditFilters: (filters: AuditFilters) => void
}

const defaultUsageFilters: UsageFilters = { userID: '', apiTokenID: '', limit: 100 }
const defaultAuditFilters: AuditFilters = {
  action: '',
  outcome: '',
  actorUserID: '',
  apiTokenID: '',
  limit: 100,
}

function activityErrorMessage(error: unknown): string {
  if (!(error instanceof ApiError)) {
    return '审计与用量数据暂时无法加载，请稍后重试'
  }
  if (error.status === 403 || error.code === 'forbidden') {
    return '当前账号没有查看审计与用量的权限'
  }
  if (error.status === 0 || error.code === 'network_error') {
    return '无法连接到 Aster Gateway，请检查服务状态'
  }
  if (error.code === 'invalid_request') {
    return '筛选条件不符合查询约束，请重置后重试'
  }
  return '审计与用量数据暂时无法加载，请稍后重试'
}

export function useActivityLogs(token: string, onUnauthorized: () => void): ActivityLogsController {
  const [state, setState] = useState<ActivityState>({
    users: [],
    apiTokens: [],
    usage: [],
    auditEvents: [],
    usageFilters: defaultUsageFilters,
    auditFilters: defaultAuditFilters,
    loading: true,
    refreshing: false,
    error: null,
    fetchedAt: null,
  })
  const [refreshVersion, setRefreshVersion] = useState(0)
  const requestVersionRef = useRef(0)
  const unauthorizedRef = useRef(onUnauthorized)
  unauthorizedRef.current = onUnauthorized

  const refresh = useCallback(() => {
    setRefreshVersion((version) => version + 1)
  }, [])

  const setUsageFilters = useCallback((usageFilters: UsageFilters) => {
    setState((current) => ({ ...current, usageFilters }))
  }, [])

  const setAuditFilters = useCallback((auditFilters: AuditFilters) => {
    setState((current) => ({ ...current, auditFilters }))
  }, [])

  useEffect(() => {
    const controller = new AbortController()
    const requestVersion = requestVersionRef.current + 1
    requestVersionRef.current = requestVersion
    setState((current) => ({
      ...current,
      loading: current.fetchedAt === null,
      refreshing: current.fetchedAt !== null,
      error: null,
    }))
    void Promise.all([
      listUsers(token, controller.signal),
      listApiTokens(token, '', controller.signal),
      listUsage(token, state.usageFilters, controller.signal),
      listAuditEvents(token, state.auditFilters, controller.signal),
    ])
      .then(([users, apiTokens, usage, auditEvents]) => {
        if (requestVersion !== requestVersionRef.current) {
          return
        }
        setState((current) => ({
          ...current,
          users,
          apiTokens,
          usage,
          auditEvents,
          loading: false,
          refreshing: false,
          error: null,
          fetchedAt: new Date(),
        }))
      })
      .catch((error: unknown) => {
        if (error instanceof DOMException && error.name === 'AbortError') {
          return
        }
        if (error instanceof ApiError && error.status === 401) {
          unauthorizedRef.current()
          return
        }
        if (requestVersion !== requestVersionRef.current) {
          return
        }
        setState((current) => ({
          ...current,
          loading: false,
          refreshing: false,
          error: activityErrorMessage(error),
        }))
      })
    return () => controller.abort()
  }, [state.auditFilters, state.usageFilters, token, refreshVersion])

  return {
    ...state,
    refresh,
    setUsageFilters,
    setAuditFilters,
  }
}
