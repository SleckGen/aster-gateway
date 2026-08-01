import { useCallback, useEffect, useRef, useState } from 'react'
import {
  ApiError,
  createProviderChannel,
  discoverProviderModels,
  listProviderChannels,
  rotateProviderChannelCredential,
  setProviderChannelStatus,
  updateProviderChannelRouting,
} from '../api/client'
import type {
  CreateProviderChannelInput,
  ProviderChannel,
  ProviderModel,
} from '../api/types'

type ChannelOperation = 'create' | 'status' | 'routing' | 'credential' | 'models'

type ChannelsState = {
  channels: ProviderChannel[]
  loading: boolean
  refreshing: boolean
  error: string | null
  fetchedAt: Date | null
  pending: Record<string, ChannelOperation>
}

export type ChannelsController = ChannelsState & {
  refresh: () => void
  create: (input: CreateProviderChannelInput) => Promise<ProviderChannel>
  setStatus: (channel: ProviderChannel, status: ProviderChannel['status']) => Promise<ProviderChannel>
  updateRouting: (channel: ProviderChannel, priority: number, weight: number) => Promise<ProviderChannel>
  rotateCredential: (channel: ProviderChannel, credential: string) => Promise<void>
  discoverModels: (channel: ProviderChannel, signal?: AbortSignal) => Promise<ProviderModel[]>
}

export function channelErrorMessage(error: unknown): string {
  if (!(error instanceof ApiError)) {
    return '渠道操作失败，请稍后重试'
  }
  const messages: Record<string, string> = {
    channel_name_conflict: '该渠道名称已经存在，请换一个名称',
    channel_not_found: '渠道已不存在，请刷新列表',
    channel_disabled: '请先启用渠道再执行此操作',
    provider_operation_unsupported: '当前服务商不支持此操作',
    provider_authentication_failed: '上游凭据验证失败，请轮换凭据后重试',
    provider_rate_limited: '上游服务暂时限流，请稍后重试',
    provider_timeout: '上游服务响应超时，请稍后重试',
    provider_unavailable: '上游服务暂时不可用，请稍后重试',
    provider_invalid_response: '上游返回了无法识别的数据',
    forbidden: '当前账号没有渠道管理权限',
    network_error: '无法连接到 Aster Gateway',
  }
  if (messages[error.code]) {
    return messages[error.code]
  }
  if (error.code === 'invalid_request') {
    return '提交内容不符合渠道字段约束，请检查后重试'
  }
  return error.message || '渠道操作失败，请稍后重试'
}

export function useChannels(token: string, onUnauthorized: () => void): ChannelsController {
  const [state, setState] = useState<ChannelsState>({
    channels: [],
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

  const replaceChannel = useCallback((channel: ProviderChannel) => {
    mutationVersionRef.current += 1
    setState((current) => ({
      ...current,
      channels: current.channels.map((item) => item.id === channel.id ? channel : item),
      fetchedAt: new Date(),
    }))
  }, [])

  const runOperation = useCallback(async <T,>(
    key: string,
    operation: ChannelOperation,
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
    void listProviderChannels(token, controller.signal)
      .then((channels) => {
        if (mutationVersion !== mutationVersionRef.current) {
          setState((current) => ({ ...current, loading: false, refreshing: false }))
          return
        }
        setState((current) => ({
          ...current,
          channels,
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
          error: channelErrorMessage(error),
        }))
      })
    return () => controller.abort()
  }, [token, refreshVersion])

  const create = useCallback((input: CreateProviderChannelInput) => runOperation(
    'create',
    'create',
    async () => {
      const channel = await createProviderChannel(token, input)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        channels: [channel, ...current.channels],
        fetchedAt: new Date(),
      }))
      return channel
    },
  ), [runOperation, token])

  const setStatus = useCallback((channel: ProviderChannel, status: ProviderChannel['status']) => runOperation(
    channel.id,
    'status',
    async () => {
      const updated = await setProviderChannelStatus(token, channel.id, status)
      replaceChannel(updated)
      return updated
    },
  ), [replaceChannel, runOperation, token])

  const updateRouting = useCallback((channel: ProviderChannel, priority: number, weight: number) => runOperation(
    channel.id,
    'routing',
    async () => {
      const updated = await updateProviderChannelRouting(token, channel.id, priority, weight)
      replaceChannel(updated)
      return updated
    },
  ), [replaceChannel, runOperation, token])

  const rotateCredential = useCallback((channel: ProviderChannel, credential: string) => runOperation(
    channel.id,
    'credential',
    async () => {
      await rotateProviderChannelCredential(token, channel.id, credential)
      mutationVersionRef.current += 1
      setState((current) => ({
        ...current,
        channels: current.channels.map((item) => item.id === channel.id
          ? { ...item, credential_configured: true }
          : item),
      }))
      setRefreshVersion((version) => version + 1)
    },
  ), [runOperation, token])

  const discoverModels = useCallback((channel: ProviderChannel, signal?: AbortSignal) => runOperation(
    channel.id,
    'models',
    async () => (await discoverProviderModels(token, channel.id, signal)).data,
  ), [runOperation, token])

  return {
    ...state,
    refresh,
    create,
    setStatus,
    updateRouting,
    rotateCredential,
    discoverModels,
  }
}
