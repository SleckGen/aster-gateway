import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ApiError,
  createApiToken,
  createUser,
  listApiTokens,
  listUsers,
  revokeApiToken,
  setUserStatus,
  updateApiTokenQuota,
} from '../api/client'
import type {
  ApiToken,
  CreateApiTokenInput,
  CreatedApiToken,
  CreateUserInput,
  User,
} from '../api/types'

type AccessOperation = 'create-user' | 'user-status' | 'create-token' | 'quota' | 'revoke'

type AccessControlState = {
  users: User[]
  apiTokens: ApiToken[]
  loading: boolean
  refreshing: boolean
  error: string | null
  fetchedAt: Date | null
  pending: Record<string, AccessOperation>
}

export type AccessControlController = AccessControlState & {
  refresh: () => void
  createUser: (input: CreateUserInput) => Promise<User>
  setUserStatus: (user: User, status: User['status']) => Promise<User>
  createApiToken: (input: CreateApiTokenInput) => Promise<CreatedApiToken>
  updateApiTokenQuota: (apiToken: ApiToken, outputTokenLimit: number | null) => Promise<ApiToken>
  revokeApiToken: (apiToken: ApiToken) => Promise<void>
}

export function accessErrorMessage(error: unknown): string {
  if (!(error instanceof ApiError)) {
    return '访问控制操作失败，请稍后重试'
  }
  const messages: Record<string, string> = {
    email_conflict: '该邮箱已经存在，请使用其他邮箱',
    user_not_found: '用户已不存在，请刷新列表',
    cannot_disable_current_user: '不能停用当前登录的管理员账号',
    api_token_not_found: 'API 令牌已不存在，请刷新列表',
    token_owner_unavailable: '令牌所属用户不可用，请选择已启用用户',
    token_quota_conflict: '新额度不能低于已用量与当前预留量之和',
    forbidden: '当前账号没有访问控制管理权限',
    network_error: '无法连接到 Aster Gateway',
  }
  if (messages[error.code]) {
    return messages[error.code]
  }
  if (error.code === 'invalid_request') {
    return '提交内容不符合字段约束，请检查后重试'
  }
  return '访问控制操作失败，请稍后重试'
}

export function useAccessControl(token: string, onUnauthorized: () => void): AccessControlController {
  const [state, setState] = useState<AccessControlState>({
    users: [],
    apiTokens: [],
    loading: true,
    refreshing: false,
    error: null,
    fetchedAt: null,
    pending: {},
  })
  const [refreshVersion, setRefreshVersion] = useState(0)
  const unauthorizedRef = useRef(onUnauthorized)
  const mutationVersionRef = useRef(0)
  unauthorizedRef.current = onUnauthorized

  const handleError = useCallback((error: unknown): never => {
    if (error instanceof ApiError && error.status === 401) {
      unauthorizedRef.current()
    }
    throw error
  }, [])

  const runOperation = useCallback(async <T,>(
    key: string,
    operation: AccessOperation,
    action: () => Promise<T>,
  ): Promise<T> => {
    setState((current) => ({
      ...current,
      pending: { ...current.pending, [key]: operation },
    }))
    try {
      return await action()
    } catch (error) {
      return handleError(error)
    } finally {
      setState((current) => {
        const pending = { ...current.pending }
        delete pending[key]
        return { ...current, pending }
      })
    }
  }, [handleError])

  const refresh = useCallback(() => {
    setRefreshVersion((version) => version + 1)
  }, [])

  useEffect(() => {
    const controller = new AbortController()
    const mutationVersion = mutationVersionRef.current
    setState((current) => ({
      ...current,
      loading: current.fetchedAt === null,
      refreshing: current.fetchedAt !== null,
      error: null,
    }))
    void Promise.all([
      listUsers(token, controller.signal),
      listApiTokens(token, '', controller.signal),
    ])
      .then(([users, apiTokens]) => {
        if (mutationVersion !== mutationVersionRef.current) {
          setState((current) => ({ ...current, loading: false, refreshing: false }))
          return
        }
        setState((current) => ({
          ...current,
          users,
          apiTokens,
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
        if (mutationVersion !== mutationVersionRef.current) {
          setState((current) => ({ ...current, loading: false, refreshing: false }))
          return
        }
        setState((current) => ({
          ...current,
          loading: false,
          refreshing: false,
          error: accessErrorMessage(error),
        }))
      })
    return () => controller.abort()
  }, [token, refreshVersion])

  const createUserAction = useCallback((input: CreateUserInput) => runOperation(
    'user:create',
    'create-user',
    async () => {
      const user = await createUser(token, input)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        users: [user, ...current.users],
        fetchedAt: new Date(),
      }))
      return user
    },
  ), [runOperation, token])

  const setUserStatusAction = useCallback((user: User, status: User['status']) => runOperation(
    `user:${user.id}`,
    'user-status',
    async () => {
      const updated = await setUserStatus(token, user.id, status)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        users: current.users.map((item) => item.id === updated.id ? updated : item),
        fetchedAt: new Date(),
      }))
      return updated
    },
  ), [runOperation, token])

  const createApiTokenAction = useCallback((input: CreateApiTokenInput) => runOperation(
    'token:create',
    'create-token',
    async () => {
      const created = await createApiToken(token, input)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        apiTokens: [created.api_token, ...current.apiTokens],
        fetchedAt: new Date(),
      }))
      return created
    },
  ), [runOperation, token])

  const updateQuotaAction = useCallback((apiToken: ApiToken, outputTokenLimit: number | null) => runOperation(
    `token:${apiToken.id}`,
    'quota',
    async () => {
      const updated = await updateApiTokenQuota(token, apiToken.id, outputTokenLimit)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        apiTokens: current.apiTokens.map((item) => item.id === updated.id ? updated : item),
        fetchedAt: new Date(),
      }))
      return updated
    },
  ), [runOperation, token])

  const revokeTokenAction = useCallback((apiToken: ApiToken) => runOperation(
    `token:${apiToken.id}`,
    'revoke',
    async () => {
      await revokeApiToken(token, apiToken.id)
      mutationVersionRef.current += 1
      const revokedAt = new Date().toISOString()
      setState((current) => ({
        ...current,
        apiTokens: current.apiTokens.map((item) => item.id === apiToken.id
          ? { ...item, status: 'revoked', revoked_at: item.revoked_at ?? revokedAt }
          : item),
      }))
      setRefreshVersion((version) => version + 1)
    },
  ), [runOperation, token])

  return {
    ...state,
    refresh,
    createUser: createUserAction,
    setUserStatus: setUserStatusAction,
    createApiToken: createApiTokenAction,
    updateApiTokenQuota: updateQuotaAction,
    revokeApiToken: revokeTokenAction,
  }
}
