import { useEffect, useState } from 'react'
import { adminGetPublicProviderTopUsers, adminGetConfigLimits } from '../api'

interface Provider {
  name: string
  monthlyLimitUSD: number
}

interface UserCost {
  user_id: number
  itcode: string
  cost_usd: number
  requests: number
  limitReached?: boolean
}

function LimitProgressBar({ spent, limit }: { spent: number; limit: number }) {
  if (limit <= 0) return <span className="text-gray-400 text-xs">无限制</span>
  const pct = Math.min((spent / limit) * 100, 100)
  const color =
    pct >= 100
      ? 'bg-red-500'
      : pct >= 80
        ? 'bg-orange-500'
        : pct >= 50
          ? 'bg-yellow-500'
          : 'bg-green-500'
  return (
    <div className="flex items-center gap-2">
      <div className="flex-1 h-1.5 rounded-full bg-gray-200 overflow-hidden">
        <div className={`h-full ${color} transition-all`} style={{ width: `${pct}%` }} />
      </div>
      <span className="text-xs font-medium text-gray-600 tabular-nums w-12 text-right">
        {spent.toFixed(2)}/{limit.toFixed(0)}
      </span>
    </div>
  )
}

export default function AdminPublicLimitsPage() {
  const [month, setMonth] = useState(() => new Date().toISOString().slice(0, 7))
  const [providers, setProviders] = useState<Provider[]>([])
  const [selectedProvider, setSelectedProvider] = useState<string | null>(null)
  const [topUsers, setTopUsers] = useState<UserCost[]>([])
  const [loading, setLoading] = useState(true)

  // Load provider list from config
  useEffect(() => {
    adminGetConfigLimits()
      .then((res) => {
        const providerList: Provider[] = (res.data.public_provider_restrictions || []).map(
          (p: any) => ({
            name: p.name,
            monthlyLimitUSD: p.monthly_limit_usd || 0,
          })
        )
        setProviders(providerList)
        if (providerList.length > 0) {
          setSelectedProvider(providerList[0].name)
        }
      })
      .catch(() => setProviders([]))
      .finally(() => setLoading(false))
  }, [])

  // Load top users for selected provider
  const loadTopUsers = (provider: string) => {
    setLoading(true)
    adminGetPublicProviderTopUsers(provider, { month, limit: 50 })
      .then((res) => {
        const limit = providers.find((p) => p.name === provider)?.monthlyLimitUSD || 0
        const users: UserCost[] = (res.data.users || []).map((u: any) => ({
          ...u,
          limitReached: limit > 0 && u.cost_usd >= limit,
        }))
        setTopUsers(users)
      })
      .catch(() => setTopUsers([]))
      .finally(() => setLoading(false))
  }

  useEffect(() => {
    if (selectedProvider) {
      loadTopUsers(selectedProvider)
    }
  }, [selectedProvider, month, providers])

  const currentProvider = providers.find((p) => p.name === selectedProvider)
  const usersAtLimit = topUsers.filter((u) => u.limitReached).length
  const usersWithHighSpend = topUsers.filter((u) => {
    const limit = currentProvider?.monthlyLimitUSD || 0
    return limit > 0 && u.cost_usd >= limit * 0.8
  }).length

  return (
    <div className="p-8">
      <div className="mb-7">
        <h2 className="text-xl font-bold text-gray-900">Public Provider 月度限制管理</h2>
        <p className="text-sm text-gray-400 mt-0.5">
          各 provider 独立月度预算，超限用户将被拒绝（返回 429）
        </p>
      </div>

      {/* Provider 配置概览 */}
      <div className="grid grid-cols-3 gap-4 mb-6">
        {providers.map((p) => (
          <div
            key={p.name}
            onClick={() => setSelectedProvider(p.name)}
            className={`rounded-xl border px-6 py-4 shadow-sm cursor-pointer transition-all ${
              selectedProvider === p.name
                ? 'bg-indigo-50 border-indigo-200 ring-2 ring-indigo-400'
                : 'bg-white border-gray-100 hover:border-gray-200'
            }`}
          >
            <div className="flex items-center justify-between mb-3">
              <h3 className="font-semibold text-gray-900">{p.name}</h3>
              {p.monthlyLimitUSD > 0 && (
                <span className="inline-flex items-center px-2 py-0.5 rounded-md text-xs font-medium bg-indigo-100 text-indigo-700">
                  已启用
                </span>
              )}
            </div>
            <p className="text-sm text-gray-600">
              {p.monthlyLimitUSD > 0 ? `$${p.monthlyLimitUSD.toFixed(0)}/月` : '无限制'}
            </p>
          </div>
        ))}
      </div>

      {/* 当前 provider 详情 */}
      {currentProvider && selectedProvider && (
        <div className="bg-white rounded-xl border border-gray-100 shadow-sm overflow-hidden mb-6">
          <div className="px-6 py-4 border-b border-gray-100">
            <div className="flex items-center justify-between">
              <div>
                <h3 className="text-sm font-semibold text-gray-700">{selectedProvider.toUpperCase()}</h3>
                <p className="text-xs text-gray-400 mt-1">
                  {month} · 月度限额{' '}
                  <span className="font-semibold text-gray-700">
                    ${currentProvider.monthlyLimitUSD.toFixed(0)}
                  </span>
                </p>
              </div>
              <input
                type="month"
                value={month}
                onChange={(e) => setMonth(e.target.value)}
                className="px-3 py-1.5 text-sm border border-gray-200 rounded-lg focus:outline-none focus:ring-2 focus:ring-indigo-400"
              />
            </div>
          </div>

          {/* 统计卡片 */}
          <div className="grid grid-cols-3 gap-4 px-6 py-5 border-b border-gray-100 bg-gray-50/50">
            <div>
              <p className="text-xs text-gray-500 mb-1">总用户数</p>
              <p className="text-2xl font-bold text-gray-900">{topUsers.length}</p>
            </div>
            <div>
              <p className="text-xs text-gray-500 mb-1">已达限制</p>
              <p className={`text-2xl font-bold ${usersAtLimit > 0 ? 'text-red-600' : 'text-gray-900'}`}>
                {usersAtLimit}
              </p>
            </div>
            <div>
              <p className="text-xs text-gray-500 mb-1">高消费（≥80%）</p>
              <p className={`text-2xl font-bold ${usersWithHighSpend > 0 ? 'text-orange-600' : 'text-gray-900'}`}>
                {usersWithHighSpend}
              </p>
            </div>
          </div>

          {/* 用户列表 */}
          <div className="overflow-x-auto">
            <table className="w-full text-sm">
              <thead className="bg-gray-50/80 border-b border-gray-100">
                <tr>
                  {['排名', '用户 ID', 'Itcode', '请求数', '月度花费', '限额占比', '状态'].map((h) => (
                    <th key={h} className="px-6 py-3 text-left text-xs font-semibold text-gray-400 uppercase tracking-wide">
                      {h}
                    </th>
                  ))}
                </tr>
              </thead>
              <tbody className="divide-y divide-gray-50">
                {loading ? (
                  Array.from({ length: 5 }).map((_, i) => (
                    <tr key={i}>
                      {Array.from({ length: 7 }).map((_, j) => (
                        <td key={j} className="px-6 py-3.5">
                          <div className="skeleton h-3 rounded w-20" />
                        </td>
                      ))}
                    </tr>
                  ))
                ) : topUsers.length === 0 ? (
                  <tr>
                    <td colSpan={7} className="px-6 py-10 text-center text-sm text-gray-400">
                      本月暂无使用记录
                    </td>
                  </tr>
                ) : (
                  topUsers.map((u, idx) => {
                    const limit = currentProvider.monthlyLimitUSD || 0
                    const isAtLimit = u.limitReached
                    const isHighSpend = limit > 0 && u.cost_usd >= limit * 0.8 && !isAtLimit
                    return (
                      <tr
                        key={`${u.user_id}-${idx}`}
                        className={`transition-colors ${
                          isAtLimit
                            ? 'bg-red-50/50'
                            : isHighSpend
                              ? 'bg-orange-50/50'
                              : 'hover:bg-gray-50/50'
                        }`}
                      >
                        <td className="px-6 py-3.5 font-medium text-gray-700">#{idx + 1}</td>
                        <td className="px-6 py-3.5 font-mono text-gray-700">{u.user_id}</td>
                        <td className="px-6 py-3.5">
                          <span className="inline-flex items-center px-2.5 py-1 rounded-lg text-xs font-medium bg-green-50 text-green-700 ring-1 ring-green-100">
                            {u.itcode || '(无)'}
                          </span>
                        </td>
                        <td className="px-6 py-3.5 text-gray-700">{u.requests.toLocaleString()}</td>
                        <td className="px-6 py-3.5 font-semibold text-gray-900">${u.cost_usd.toFixed(2)}</td>
                        <td className="px-6 py-3.5">
                          <LimitProgressBar spent={u.cost_usd} limit={limit} />
                        </td>
                        <td className="px-6 py-3.5">
                          {isAtLimit ? (
                            <span className="inline-flex items-center px-2 py-0.5 rounded-md text-xs font-medium bg-red-100 text-red-700 ring-1 ring-red-200">
                              已达限制
                            </span>
                          ) : isHighSpend ? (
                            <span className="inline-flex items-center px-2 py-0.5 rounded-md text-xs font-medium bg-orange-100 text-orange-700 ring-1 ring-orange-200">
                              接近限制
                            </span>
                          ) : (
                            <span className="text-gray-400 text-xs">正常</span>
                          )}
                        </td>
                      </tr>
                    )
                  })
                )}
              </tbody>
            </table>
          </div>
        </div>
      )}

      {/* 配置说明 */}
      <div className="bg-blue-50 border border-blue-200 rounded-xl p-4">
        <h4 className="text-sm font-semibold text-blue-900 mb-2">配置说明</h4>
        <ul className="text-xs text-blue-800 space-y-1">
          <li>• 每个 provider 的月度限额独立计算，互不影响</li>
          <li>• 月度限额为 0 时表示无限制（该 provider 不受限）</li>
          <li>• 超限用户收到 429 错误，提示"Monthly spending limit exceeded. Please try again next month."</li>
          <li>• 配置在 config.yaml 的 public_providers 下，格式：monthly_limit_usd: 100</li>
          <li>• 月度成本每天早上 00:00（UTC+8）重置，不是按自然月（开发中可能需要调整时区）</li>
        </ul>
      </div>
    </div>
  )
}
