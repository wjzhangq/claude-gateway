import { BrowserRouter, Routes, Route, Navigate, useParams } from 'react-router-dom'
import { AuthProvider } from './context/AuthContext'
import { RequireAuth, RequireAdmin } from './components/RequireAuth'
import ToastContainer from './components/Toast'
import Layout from './components/Layout'
import LoginPage from './pages/LoginPage'
import PendingPage from './pages/PendingPage'
import DashboardPage from './pages/DashboardPage'
import APIKeysPage from './pages/APIKeysPage'
import UsagePage from './pages/UsagePage'
import AdminUsersPage from './pages/AdminUsersPage'
import AdminKeysPage from './pages/AdminKeysPage'
import AdminApplicationsPage from './pages/AdminApplicationsPage'
import AdminUsagePage from './pages/AdminUsagePage'
import AdminBackendsPage from './pages/AdminBackendsPage'
import AdminUserDailyPage from './pages/AdminUserDailyPage'
import AdminPublicStatsPage from './pages/AdminPublicStatsPage'
import AdminPublicUsagePage from './pages/AdminPublicUsagePage'
import AdminPublicLimitsPage from './pages/AdminPublicLimitsPage'
import AdminQuotaPage from './pages/AdminQuotaPage'
import AdminPerfTestPage from './pages/AdminPerfTestPage'
import AdminInsightPage from './pages/AdminInsightPage'
import PlaygroundPage from './pages/PlaygroundPage'

// RedirectUserInsight maps the old /admin/insight/user/:id deep link onto the
// merged tabbed page (?tab=user&uid=:id).
function RedirectUserInsight() {
  const { id } = useParams<{ id: string }>()
  return <Navigate to={`/admin/insight?tab=user&uid=${id}`} replace />
}

export default function App() {
  return (
    <AuthProvider>
      <ToastContainer />
      <BrowserRouter>
        <Routes>
          <Route path="/login" element={<LoginPage />} />
          <Route path="/pending" element={<PendingPage />} />
          <Route element={<RequireAuth />}>
            <Route element={<Layout />}>
              <Route path="/dashboard" element={<DashboardPage />} />
              <Route path="/keys" element={<APIKeysPage />} />
              <Route path="/usage" element={<UsagePage />} />
              <Route path="/playground" element={<PlaygroundPage />} />
              <Route element={<RequireAdmin />}>
                <Route path="/admin/users" element={<AdminUsersPage />} />
                <Route path="/admin/keys" element={<AdminKeysPage />} />
                <Route path="/admin/applications" element={<AdminApplicationsPage />} />
                <Route path="/admin/usage" element={<AdminUsagePage />} />
                <Route path="/admin/backends" element={<AdminBackendsPage />} />
                <Route path="/admin/public/stats" element={<AdminPublicStatsPage />} />
                <Route path="/admin/public/usage" element={<AdminPublicUsagePage />} />
                <Route path="/admin/public/limits" element={<AdminPublicLimitsPage />} />
                <Route path="/admin/user-daily" element={<AdminUserDailyPage />} />
                <Route path="/admin/quota" element={<AdminQuotaPage />} />
                <Route path="/admin/perftest" element={<AdminPerfTestPage />} />
                <Route path="/admin/insight" element={<AdminInsightPage />} />
                <Route path="/admin/insight/ranking" element={<Navigate to="/admin/insight?tab=ranking" replace />} />
                <Route path="/admin/insight/user" element={<Navigate to="/admin/insight?tab=user" replace />} />
                <Route path="/admin/insight/user/:id" element={<RedirectUserInsight />} />
                <Route path="/admin/insight/org" element={<Navigate to="/admin/insight?tab=org" replace />} />
              </Route>
            </Route>
          </Route>
          <Route path="*" element={<Navigate to="/dashboard" replace />} />
        </Routes>
      </BrowserRouter>
    </AuthProvider>
  )
}
