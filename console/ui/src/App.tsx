import { ApiError, AuthProvider, ErrorState, FransHubProvider, useMe } from '@franshub/ui-shell';
import { Notifications } from '@mantine/notifications';
import { QueryClientProvider } from '@tanstack/react-query';
import { lazy, Suspense, useCallback, useEffect, useState, type ReactNode } from 'react';
import { BrowserRouter, Route, Routes } from 'react-router';
import { onUnauthorized } from './api/client';
import { makeQueryClient } from './api/queryClient';
import { Loading } from './components/QueryState';
import { cspNonce } from './lib/cspNonce';
import { Shell } from './Shell';

const ClustersPage = lazy(() => import('./pages/Clusters'));
const NewClusterPage = lazy(() => import('./pages/NewCluster'));
const ClusterPage = lazy(() => import('./pages/Cluster'));
const UsagePage = lazy(() => import('./pages/Usage'));
const OverviewPage = lazy(() => import('./pages/Overview'));
const TokensPage = lazy(() => import('./pages/Tokens'));
const RobotsPage = lazy(() => import('./pages/Robots'));
const PeoplePage = lazy(() => import('./pages/People'));
const NamesPage = lazy(() => import('./pages/Names'));
const PersonPage = lazy(() => import('./pages/Person'));
const AuditPage = lazy(() => import('./pages/Audit'));
const AboutPage = lazy(() => import('./pages/About'));
const NotFoundPage = lazy(() => import('./pages/NotFound'));
const LoginPage = lazy(() => import('./pages/Login'));
const SignInPage = lazy(() => import('./pages/SignIn'));

const nonce = cspNonce();
const styleNonce = nonce ? () => nonce : undefined;

export function AppRoutes() {
  return (
    <Suspense fallback={<Loading />}>
      <Routes>
        <Route index element={<ClustersPage />} />
        <Route path="new" element={<NewClusterPage />} />
        <Route path="clusters/:name" element={<ClusterPage />} />
        <Route path="usage" element={<UsagePage />} />
        <Route path="overview" element={<OverviewPage />} />
        <Route path="tokens" element={<TokensPage />} />
        <Route path="robots" element={<RobotsPage />} />
        <Route path="people" element={<PeoplePage />} />
        <Route path="people/:name" element={<PersonPage />} />
        <Route path="names" element={<NamesPage />} />
        <Route path="login" element={<LoginPage />} />
        <Route path="audit" element={<AuditPage />} />
        <Route path="about" element={<AboutPage />} />
        <Route path="*" element={<NotFoundPage />} />
      </Routes>
    </Suspense>
  );
}

function SignedIn({ children }: { children: ReactNode }) {
  const { me, error, refresh } = useMe();
  if (me) return children;
  if (!error) return <Loading />;
  // The groups of a person who is signed in can lose every role. A new sign-in then shows which groups arrive.
  if (error instanceof ApiError && error.status === 403) {
    return (
      <Suspense fallback={<Loading />}>
        <SignInPage loginHref="/auth/login?return=%2F" errorCode="no_access" />
      </Suspense>
    );
  }
  return (
    <main className="fc-standalone">
      <div className="fc-standalone-body">
        <h1 className="fc-sr">FastCluster</h1>
        <ErrorState title="The console cannot load your account" message={error.message} onRetry={() => void refresh()} />
      </div>
    </main>
  );
}

export function App() {
  const [client] = useState(makeQueryClient);
  const [loginError] = useState(() => new URLSearchParams(window.location.search).get('loginError'));
  const [loginHref, setLoginHref] = useState<string | null>(null);

  const signedOut = useCallback(
    (href: string) => {
      client.clear();
      setLoginHref(href);
    },
    [client],
  );
  const redirect = useCallback(
    (url: string) => {
      if (url.startsWith('/auth/login')) signedOut(url);
      else window.location.assign(url);
    },
    [signedOut],
  );
  useEffect(() => {
    onUnauthorized(signedOut);
    return () => onUnauthorized(null);
  }, [signedOut]);

  let content: ReactNode;
  if (loginError !== null || loginHref !== null) {
    content = (
      <Suspense fallback={<Loading />}>
        <SignInPage loginHref={loginHref ?? '/auth/login?return=%2F'} errorCode={loginError} />
      </Suspense>
    );
  } else {
    content = (
      <AuthProvider redirect={redirect}>
        <SignedIn>
          <BrowserRouter>
            <Shell>
              <AppRoutes />
            </Shell>
          </BrowserRouter>
        </SignedIn>
      </AuthProvider>
    );
  }
  return (
    <QueryClientProvider client={client}>
      <FransHubProvider {...(styleNonce ? { getStyleNonce: styleNonce } : {})}>
        <Notifications position="top-right" />
        {content}
      </FransHubProvider>
    </QueryClientProvider>
  );
}
