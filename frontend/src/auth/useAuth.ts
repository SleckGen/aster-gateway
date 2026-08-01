import { useCallback, useEffect, useState } from 'react'
import { ApiError, currentUser, login as requestLogin } from '../api/client'
import type { User } from '../api/types'
import { clearSessionToken, readSessionToken, writeSessionToken } from './session'

type AuthState =
  | { phase: 'checking' }
  | { phase: 'anonymous' }
  | { phase: 'unavailable'; message: string }
  | { phase: 'authenticated'; token: string; user: User }

export type AuthController = {
  state: AuthState
  login: (email: string, password: string, signal?: AbortSignal) => Promise<void>
  logout: () => void
  retry: () => void
}

function isActiveAdmin(user: User): boolean {
  return user.role === 'admin' && user.status === 'active'
}

function sessionValidationMessage(error: unknown): string {
  if (error instanceof ApiError && (error.code === 'network_error' || error.status === 0)) {
    return '暂时无法连接 Aster Gateway，你的标签页会话仍已保留。'
  }
  if (error instanceof ApiError && error.status === 403) {
    return '当前会话暂时无法完成权限验证，请重试或退出后重新登录。'
  }
  return '服务暂时无法验证当前会话，你的标签页会话仍已保留。'
}

export function useAuth(): AuthController {
  const [state, setState] = useState<AuthState>({ phase: 'checking' })
  const [validationVersion, setValidationVersion] = useState(0)

  const logout = useCallback(() => {
    clearSessionToken()
    setState({ phase: 'anonymous' })
  }, [])

  const retry = useCallback(() => {
    setState({ phase: 'checking' })
    setValidationVersion((version) => version + 1)
  }, [])

  useEffect(() => {
    const token = readSessionToken()
    if (!token) {
      setState({ phase: 'anonymous' })
      return
    }
    const controller = new AbortController()
    void currentUser(token, controller.signal)
      .then((user) => {
        if (!isActiveAdmin(user)) {
          clearSessionToken()
          setState({ phase: 'anonymous' })
          return
        }
        setState({ phase: 'authenticated', token, user })
      })
      .catch((error: unknown) => {
        if (error instanceof DOMException && error.name === 'AbortError') {
          return
        }
        if (error instanceof ApiError && error.status === 401) {
          clearSessionToken()
          setState({ phase: 'anonymous' })
          return
        }
        setState({ phase: 'unavailable', message: sessionValidationMessage(error) })
      })
    return () => controller.abort()
  }, [validationVersion])

  const login = useCallback(async (email: string, password: string, signal?: AbortSignal) => {
    const response = await requestLogin(email, password, signal)
    if (!isActiveAdmin(response.user)) {
      throw new ApiError('当前账号没有管理后台权限', 403, 'admin_access_required')
    }
    writeSessionToken(response.access_token)
    setState({ phase: 'authenticated', token: response.access_token, user: response.user })
  }, [])

  return { state, login, logout, retry }
}
