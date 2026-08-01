import { useCallback, useEffect, useState } from 'react'
import { ApiError, currentUser, login as requestLogin } from '../api/client'
import type { User } from '../api/types'
import { clearSessionToken, readSessionToken, writeSessionToken } from './session'

type AuthState =
  | { phase: 'checking' }
  | { phase: 'anonymous' }
  | { phase: 'authenticated'; token: string; user: User }

export type AuthController = {
  state: AuthState
  login: (email: string, password: string, signal?: AbortSignal) => Promise<void>
  logout: () => void
}

function isActiveAdmin(user: User): boolean {
  return user.role === 'admin' && user.status === 'active'
}

export function useAuth(): AuthController {
  const [state, setState] = useState<AuthState>({ phase: 'checking' })

  const logout = useCallback(() => {
    clearSessionToken()
    setState({ phase: 'anonymous' })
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
        clearSessionToken()
        setState({ phase: 'anonymous' })
      })
    return () => controller.abort()
  }, [])

  const login = useCallback(async (email: string, password: string, signal?: AbortSignal) => {
    const response = await requestLogin(email, password, signal)
    if (!isActiveAdmin(response.user)) {
      throw new ApiError('当前账号没有管理后台权限', 403, 'admin_access_required')
    }
    writeSessionToken(response.access_token)
    setState({ phase: 'authenticated', token: response.access_token, user: response.user })
  }, [])

  return { state, login, logout }
}
