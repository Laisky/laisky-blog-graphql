/* eslint-disable react-refresh/only-export-components */
import { ArrowRight, GitFork, Info, KeyRound, Lock } from 'lucide-react';
import { useEffect, useMemo, useRef, useState } from 'react';
import { Link, useLocation, useNavigate, useSearchParams } from 'react-router-dom';

import { ThemeToggle } from '@/components/theme/theme-toggle';
import { Button } from '@/components/ui/button';
import { Card, CardContent, CardHeader } from '@/components/ui/card';
import { Input } from '@/components/ui/input';
import { LaiskyLink } from '@/components/ui/laisky-link';
import { StatusBanner, type StatusState } from '@/components/ui/status-banner';
import { fetchGraphQL } from '@/lib/graphql';
import { getPasskeyCredentialJSON } from '@/lib/passkey';
import { buildSsoRedirectUrl, isSsoKeyLoginEnabled, parseRedirectTarget, planSsoRedirect } from '@/lib/sso-redirect';
import { SsoAPIKeyPanel } from '@/pages/sso-api-key-panel';
import { clearSsoToken, loadSsoToken, resolveSiblingSsoPath, storeSsoToken } from '@/lib/sso-session';
import {
  SSO_SESSION_CHECK_QUERY,
  USER_GITHUB_OAUTH_START_MUTATION,
  USER_LOGIN_MUTATION,
  USER_LOGIN_WITH_EMAIL_CODE_MUTATION,
  USER_PASSKEY_LOGIN_FINISH_MUTATION,
  USER_PASSKEY_LOGIN_START_MUTATION,
  USER_REGISTER_MUTATION,
  USER_REQUEST_EMAIL_CODE_MUTATION,
  type SsoEmailCodeLoginResponse,
  type SsoEmailCodeResponse,
  type SsoGithubOAuthStartResponse,
  type SsoLoginResponse,
  type SsoPasskeyLoginResponse,
  type SsoPasskeyStartResponse,
  type SsoRegisterResponse,
} from '@/pages/sso-login-api';
import {
  canStartGithubOAuth,
  canSubmitSsoLogin,
  describeSsoAuthError,
  isTotpRequiredError,
  isTurnstileEnabled,
  isTurnstileFailedError,
  isTurnstileRequiredError,
} from '@/pages/sso-login-state';
import { resolveAuthenticatedRedirect } from '@/pages/sso-session-redirect';
import { getTurnstileAPI, loadTurnstileScript } from '@/pages/sso-turnstile';

export { buildRedirectUrlWithToken, parseRedirectTarget } from '@/lib/sso-redirect';
export {
  canStartGithubOAuth,
  canSubmitSsoLogin,
  isTotpRequiredError,
  isTurnstileEnabled,
  isTurnstileRequiredError,
} from '@/pages/sso-login-state';
export { resolveAuthenticatedRedirect } from '@/pages/sso-session-redirect';
// describeHandoffFailure names the failed code handoff without echoing the target.
function describeHandoffFailure(target: URL): string {
  try {
    if (planSsoRedirect(target).kind === 'client-code') return 'Unable to complete SSO code handoff.';
  } catch {
    // The planner already validated this target; fall through to the Blog wording.
  }
  return 'Unable to complete Blog SSO code handoff.';
}

// isPasskeyCancellation reports whether a WebAuthn ceremony ended because the user
// dismissed the prompt or it timed out. Browsers report both as a NotAllowedError
// DOMException, which is an expected outcome rather than a sign-in failure.
function isPasskeyCancellation(error: unknown): boolean {
  return typeof error === 'object' && error !== null && 'name' in error && (error as { name: unknown }).name === 'NotAllowedError';
}

// SsoLoginPageProps configures the optional sign-in providers shown on the SSO login page.
export interface SsoLoginPageProps {
  turnstileSiteKey?: string;
  // githubOAuthEnabled controls whether the "Continue with GitHub" button is shown.
  // It defaults to false so the button stays hidden until the backend confirms
  // GitHub OAuth is configured, avoiding a dead button that only errors on click.
  githubOAuthEnabled?: boolean;
}

// SsoLoginPage renders the SSO sign-in and registration form, including passkey,
// GitHub, email-code, TOTP and on-demand Turnstile steps.
export function SsoLoginPage(props: SsoLoginPageProps) {
  const resolvedTurnstileSiteKey = (props.turnstileSiteKey ?? '').trim();
  const turnstileEnabled = isTurnstileEnabled(resolvedTurnstileSiteKey);
  const githubOAuthEnabled = props.githubOAuthEnabled ?? false;
  const [searchParams] = useSearchParams();
  const navigate = useNavigate();
  const location = useLocation();
  const redirectParam = searchParams.get('redirect_to');
  const hasRedirectParam = (redirectParam ?? '').trim().length > 0;
  const origin = window.location.origin;
  const profilePath = resolveSiblingSsoPath(location.pathname, 'profile');
  const tokenPath = resolveSiblingSsoPath(location.pathname, 'token');

  const redirectTarget = useMemo(() => {
    return parseRedirectTarget(redirectParam, origin);
  }, [origin, redirectParam]);

  // isCheckingSession gates the page while we confirm whether a stored token still
  // represents a live session. It starts true only when a token is present so
  // anonymous visitors see the form immediately without a verification flash.
  const keyLoginEnabled = isSsoKeyLoginEnabled(redirectTarget.url);
  const selectKeyMode = keyLoginEnabled && searchParams.get('key_login') === '1';
  const [namedKeySession, setNamedKeySession] = useState(() => selectKeyMode ? loadSsoToken() : '');
  const [keySessionGeneration, setKeySessionGeneration] = useState(0);
  const [isCheckingSession, setIsCheckingSession] = useState(() => !selectKeyMode && loadSsoToken().length > 0);
  const [mode, setMode] = useState<'login' | 'register'>('login');
  const [loginMethod, setLoginMethod] = useState<'password' | 'email_code'>('password');
  const [account, setAccount] = useState('');
  const [displayName, setDisplayName] = useState('');
  const [password, setPassword] = useState('');
  const [emailCode, setEmailCode] = useState('');
  const [totpCode, setTotpCode] = useState('');
  const [totpRequired, setTotpRequired] = useState(false);
  const [status, setStatus] = useState<StatusState | null>(null);
  const [isSubmitting, setIsSubmitting] = useState(false);
  const [isEmailCodeSending, setIsEmailCodeSending] = useState(false);
  const [isGithubSubmitting, setIsGithubSubmitting] = useState(false);
  const [isPasskeySubmitting, setIsPasskeySubmitting] = useState(false);
  const [turnstileToken, setTurnstileToken] = useState('');
  const [turnstileMessage, setTurnstileMessage] = useState<string | null>(null);
  // turnstileChallengeActive turns true only after the backend demands a challenge
  // for this client. Turnstile is configured site-wide but hidden until then, so
  // low-risk users never see it.
  const [turnstileChallengeActive, setTurnstileChallengeActive] = useState(false);
  const turnstileContainerRef = useRef<HTMLDivElement | null>(null);
  const turnstileWidgetIDRef = useRef<string | null>(null);

  const turnstileChallengeRequired = turnstileEnabled && turnstileChallengeActive;

  const canSubmit = canSubmitSsoLogin({
    mode,
    loginMethod,
    hasRedirectTarget: Boolean(redirectTarget.url),
    redirectRequested: hasRedirectParam,
    account,
    password,
    displayName,
    emailCode,
    isSubmitting,
    isTurnstileEnabled: turnstileChallengeRequired,
    turnstileToken,
    totpRequired,
    totpCode,
  });
  const canStartGithub = canStartGithubOAuth({
    isSubmitting: isSubmitting || isGithubSubmitting || isPasskeySubmitting,
    isTurnstileEnabled: turnstileChallengeRequired,
    turnstileToken,
  });
  const canSendEmailCode =
    account.trim().length > 0 && !isEmailCodeSending && !isSubmitting && (!turnstileChallengeRequired || turnstileToken.trim().length > 0);
  const canStartPasskey = canStartGithubOAuth({
    isSubmitting: isSubmitting || isGithubSubmitting || isPasskeySubmitting,
    isTurnstileEnabled: turnstileChallengeRequired,
    turnstileToken,
  });

  const resetTurnstile = () => {
    const widgetID = turnstileWidgetIDRef.current;
    const api = getTurnstileAPI();
    if (widgetID && api) {
      api.reset(widgetID);
    }
    setTurnstileToken('');
  };

  // handleChallengeError reveals a fresh Turnstile challenge when the backend asks
  // for one or could not verify the supplied one. It returns true when handled.
  const handleChallengeError = (message: string): boolean => {
    if (isTurnstileRequiredError(message)) {
      setTurnstileChallengeActive(true);
      resetTurnstile();
      setStatus({ tone: 'info', message: 'Please complete the security verification to continue.' });
      return true;
    }
    if (isTurnstileFailedError(message)) {
      setTurnstileChallengeActive(true);
      resetTurnstile();
      setStatus({ tone: 'info', message: 'Security verification could not be confirmed. Please complete it again.' });
      return true;
    }
    return false;
  };

  // leaveWithSession persists the issued session on the SSO origin before handing
  // it to an external application, so a later visit to SSO (for example from
  // another application) is recognized instead of asking for credentials again.
  const leaveWithSession = async (target: URL, token: string) => {
    storeSsoToken(token);
    if (selectKeyMode && isSsoKeyLoginEnabled(target)) {
      setNamedKeySession(token);
      setKeySessionGeneration((value) => value + 1);
      setStatus({ tone: 'success', message: 'Signed in. Select a named API key or sign in directly below.' });
      return;
    }
    const redirect = await buildSsoRedirectUrl(target, token);
    window.location.assign(redirect);
  };

  useEffect(() => {
    if (!turnstileChallengeRequired) {
      setTurnstileToken('');
      setTurnstileMessage(null);
      return;
    }

    let isCancelled = false;
    setTurnstileMessage('Loading security challenge...');
    setTurnstileToken('');

    loadTurnstileScript(window.document)
      .then((turnstile) => {
        if (isCancelled || !turnstileContainerRef.current) {
          return;
        }

        const widgetID = turnstile.render(turnstileContainerRef.current, {
          sitekey: resolvedTurnstileSiteKey,
          callback: (token: string) => {
            setTurnstileToken(token);
            setTurnstileMessage(null);
          },
          'expired-callback': () => {
            setTurnstileToken('');
            setTurnstileMessage('Security verification expired. Please complete it again.');
          },
          'error-callback': () => {
            setTurnstileToken('');
            setTurnstileMessage('Security verification failed. Please retry.');
          },
          'timeout-callback': () => {
            setTurnstileToken('');
            setTurnstileMessage('Security verification timed out. Please retry.');
          },
        });

        turnstileWidgetIDRef.current = widgetID;
        setTurnstileMessage('Please complete the security verification.');
      })
      .catch(() => {
        if (!isCancelled) {
          setTurnstileToken('');
          setTurnstileMessage('Unable to load security verification. Refresh and try again.');
        }
      });

    return () => {
      isCancelled = true;
      const widgetID = turnstileWidgetIDRef.current;
      const api = getTurnstileAPI();
      if (widgetID && api) {
        api.remove(widgetID);
      }
      turnstileWidgetIDRef.current = null;
    };
  }, [resolvedTurnstileSiteKey, turnstileChallengeRequired]);

  // On mount, check whether the visitor already holds a valid session. If the stored
  // token still authenticates, skip the form and send them straight on: to the
  // requested redirect target when one is set, otherwise to their profile.
  useEffect(() => {
    if (selectKeyMode) { setIsCheckingSession(false); return; }
    const token = loadSsoToken();
    if (!token) {
      // No stored session; nothing to verify. Anonymous visitors use the form.
      setIsCheckingSession(false);
      return;
    }

    let isCancelled = false;
    void (async () => {
      try {
        // Confirm the stored token still authenticates before trusting it. An expired
        // or revoked token must not trigger a redirect (which could loop back here or
        // land on a broken profile), so treat any failure as "not signed in".
        await fetchGraphQL(token, SSO_SESSION_CHECK_QUERY);
      } catch {
        if (!isCancelled) {
          clearSsoToken();
          setIsCheckingSession(false);
        }
        return;
      }

      if (isCancelled) {
        return;
      }

      const decision = resolveAuthenticatedRedirect({
        token,
        redirectTarget,
        redirectRequested: hasRedirectParam,
      });

      if (decision.kind === 'handoff') {
        // Blog, registered clients and issuer pages never receive a URL bearer:
        // issue a bound code, bootstrap, or open the issuer page directly.
        try {
          const redirect = await buildSsoRedirectUrl(decision.target, token);
          if (!isCancelled) window.location.assign(redirect);
        } catch {
          if (!isCancelled) {
            setStatus({ tone: 'error', message: describeHandoffFailure(decision.target) });
            setIsCheckingSession(false);
          }
        }
        return;
      }

      if (decision.kind === 'external') {
        // Hand the live session to the requested app and leave the SPA. Keep the
        // checking screen up while the browser navigates away.
        window.location.assign(decision.url);
        return;
      }

      if (decision.kind === 'profile') {
        navigate(profilePath);
        return;
      }

      // A redirect was requested but is invalid; reveal the form so its banner can
      // explain why the target could not be honored.
      setIsCheckingSession(false);
    })();

    return () => {
      isCancelled = true;
    };
  }, [redirectTarget, hasRedirectParam, navigate, profilePath, selectKeyMode]);

  const handleSubmit = async (event: React.FormEvent<HTMLFormElement>) => {
    event.preventDefault();
    if (isSubmitting) {
      return;
    }

    // Only a requested-but-invalid redirect target blocks login. When no redirect_to
    // was provided the user is signing in directly and will be sent to their profile.
    if (mode === 'login' && hasRedirectParam && !redirectTarget.url) {
      setStatus({ tone: 'error', message: redirectTarget.error ?? 'Invalid redirect_to parameter.' });
      return;
    }

    if (!account) {
      setStatus({ tone: 'error', message: 'Please enter your account.' });
      return;
    }

    if (mode === 'register' && !displayName) {
      setStatus({ tone: 'error', message: 'Please enter your display name.' });
      return;
    }
    if (mode === 'register' && !emailCode.trim()) {
      setStatus({ tone: 'error', message: 'Please enter the email verification code.' });
      return;
    }
    if (mode === 'login' && loginMethod === 'password' && !password) {
      setStatus({ tone: 'error', message: 'Please enter your password.' });
      return;
    }
    if (mode === 'login' && loginMethod === 'email_code' && !emailCode.trim()) {
      setStatus({ tone: 'error', message: 'Please enter the email verification code.' });
      return;
    }

    if (turnstileChallengeRequired && !turnstileToken) {
      setStatus({ tone: 'error', message: 'Please complete the security verification challenge.' });
      return;
    }

    setIsSubmitting(true);
    setStatus({ tone: 'info', message: mode === 'login' ? 'Authenticating...' : 'Creating account...' });

    try {
      if (mode === 'register') {
        const data = await fetchGraphQL<SsoRegisterResponse>('', USER_REGISTER_MUTATION, {
          account,
          password,
          displayName,
          emailCode,
          turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
        });
        setStatus({ tone: 'success', message: data.UserRegister?.msg ?? 'Registration complete. You can sign in now.' });
        setMode('login');
        setPassword('');
        if (turnstileChallengeRequired) {
          resetTurnstile();
          setTurnstileMessage('Please complete the security verification again.');
        }
        return;
      }

      const token =
        loginMethod === 'email_code'
          ? (
              await fetchGraphQL<SsoEmailCodeLoginResponse>('', USER_LOGIN_WITH_EMAIL_CODE_MUTATION, {
                account,
                emailCode,
                turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
              })
            ).UserLoginWithEmailCode?.token
          : (
              await fetchGraphQL<SsoLoginResponse>('', USER_LOGIN_MUTATION, {
                account,
                password,
                totpCode: totpCode.trim() ? totpCode : null,
                turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
              })
            ).UserLogin?.token;
      if (!token) {
        throw new Error('Login succeeded but no token was returned.');
      }

      if (redirectTarget.url) {
        setStatus({ tone: 'success', message: 'Login successful. Redirecting...' });
        await leaveWithSession(redirectTarget.url, token);
        return;
      }

      // No redirect target: this is a direct SSO sign-in. Persist the session token
      // so the profile page can authenticate its GraphQL calls, then navigate there.
      storeSsoToken(token);
      setStatus({ tone: 'success', message: 'Login successful. Opening your profile...' });
      navigate(profilePath);
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Login failed. Please try again.';

      // The client tripped the risk thresholds and must solve a Turnstile
      // challenge, or the supplied one could not be verified. Reveal the widget
      // and prompt to complete it, then retry.
      if (handleChallengeError(message)) {
        return;
      }

      // The backend accepted the password but the account has TOTP enabled and
      // no code was supplied. Reveal the TOTP field and prompt for a second step
      // instead of surfacing this as a login failure. Passing the password step
      // earned this client a short allowance on the server, so the TOTP step does
      // not need another challenge; the widget returns only if the server asks.
      if (mode === 'login' && isTotpRequiredError(message)) {
        setTurnstileChallengeActive(false);
        setTotpRequired(true);
        setTotpCode('');
        setStatus({ tone: 'info', message: 'Enter the 6-digit code from your authenticator app to continue.' });
        return;
      }

      // Any token supplied this attempt was consumed; refresh it before the next.
      if (turnstileChallengeRequired) {
        resetTurnstile();
        setTurnstileMessage('Please complete the security verification again.');
      }

      setStatus({
        tone: 'error',
        message: describeSsoAuthError(message, { emailCode: mode === 'login' && loginMethod === 'email_code' }),
      });
    } finally {
      setIsSubmitting(false);
    }
  };

  const handleSendEmailCode = async () => {
    if (!canSendEmailCode) {
      return;
    }
    setIsEmailCodeSending(true);
    setStatus({ tone: 'info', message: 'Sending verification code...' });
    try {
      const purpose = mode === 'register' ? 'register' : 'login';
      const data = await fetchGraphQL<SsoEmailCodeResponse>('', USER_REQUEST_EMAIL_CODE_MUTATION, {
        account,
        purpose,
        turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
      });
      setStatus({ tone: 'success', message: data.UserRequestEmailCode?.msg ?? 'Verification code sent.' });
      if (turnstileChallengeRequired) {
        resetTurnstile();
        setTurnstileMessage('Please complete the security verification again.');
      }
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Failed to send verification code.';
      if (handleChallengeError(message)) {
        return;
      }
      setStatus({ tone: 'error', message: describeSsoAuthError(message) });
      if (turnstileChallengeRequired) {
        resetTurnstile();
        setTurnstileMessage('Please complete the security verification again.');
      }
    } finally {
      setIsEmailCodeSending(false);
    }
  };

  const handleGithubOAuth = async () => {
    if (isSubmitting || isGithubSubmitting) {
      return;
    }

    if (redirectParam && !redirectTarget.url) {
      setStatus({ tone: 'error', message: redirectTarget.error ?? 'Invalid redirect_to parameter.' });
      return;
    }

    if (turnstileChallengeRequired && !turnstileToken) {
      setStatus({ tone: 'error', message: 'Please complete the security verification challenge.' });
      return;
    }

    setIsGithubSubmitting(true);
    setStatus({ tone: 'info', message: 'Opening GitHub...' });
    try {
      const data = await fetchGraphQL<SsoGithubOAuthStartResponse>('', USER_GITHUB_OAUTH_START_MUTATION, {
        redirectTo: redirectTarget.url ? redirectTarget.url.toString() : null,
        turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
      });
      const authorizeURL = data.UserGithubOAuthStart?.authorize_url;
      if (!authorizeURL) {
        throw new Error('GitHub authorization URL was not returned.');
      }
      window.location.assign(authorizeURL);
    } catch (error) {
      const message = error instanceof Error ? error.message : 'Failed to start GitHub sign in.';
      if (handleChallengeError(message)) {
        return;
      }
      setStatus({ tone: 'error', message: describeSsoAuthError(message) });
      if (turnstileChallengeRequired) {
        resetTurnstile();
        setTurnstileMessage('Please complete the security verification again.');
      }
    } finally {
      setIsGithubSubmitting(false);
    }
  };

  const handlePasskeyLogin = async () => {
    if (isSubmitting || isGithubSubmitting || isPasskeySubmitting) {
      return;
    }

    if (redirectParam && !redirectTarget.url) {
      setStatus({ tone: 'error', message: redirectTarget.error ?? 'Invalid redirect_to parameter.' });
      return;
    }

    if (turnstileChallengeRequired && !turnstileToken) {
      setStatus({ tone: 'error', message: 'Please complete the security verification challenge.' });
      return;
    }

    setIsPasskeySubmitting(true);
    setStatus({ tone: 'info', message: 'Waiting for passkey...' });
    try {
      const start = await fetchGraphQL<SsoPasskeyStartResponse>('', USER_PASSKEY_LOGIN_START_MUTATION, {
        redirectTo: redirectTarget.url ? redirectTarget.url.toString() : null,
        turnstileToken: turnstileChallengeRequired ? turnstileToken : null,
      });
      const credentialJSON = await getPasskeyCredentialJSON(start.UserStartPasskeyLogin.options_json);
      const finish = await fetchGraphQL<SsoPasskeyLoginResponse>('', USER_PASSKEY_LOGIN_FINISH_MUTATION, {
        session: start.UserStartPasskeyLogin.session,
        credentialJSON,
      });
      const token = finish.UserFinishPasskeyLogin?.token;
      if (!token) {
        throw new Error('Passkey login succeeded but no token was returned.');
      }
      const target = new URL(finish.UserFinishPasskeyLogin.redirect_to || '/profile', window.location.origin);
      setStatus({ tone: 'success', message: 'Passkey accepted. Redirecting...' });
      await leaveWithSession(target, token);
    } catch (error) {
      if (isPasskeyCancellation(error)) {
        // The user dismissed the passkey prompt (or it timed out); the browser's
        // raw explanation is not actionable, so show a neutral notice instead.
        setStatus({ tone: 'info', message: 'Passkey sign-in was cancelled.' });
      } else {
        const message = error instanceof Error ? error.message : 'Passkey login failed.';
        if (handleChallengeError(message)) {
          return;
        }
        setStatus({ tone: 'error', message: describeSsoAuthError(message) });
      }
      // The start mutation consumed any challenge token supplied this attempt.
      if (turnstileChallengeRequired) {
        resetTurnstile();
        setTurnstileMessage('Please complete the security verification again.');
      }
    } finally {
      setIsPasskeySubmitting(false);
    }
  };

  const redirectStatus: StatusState =
    mode === 'register'
      ? { tone: 'info', message: 'Registration mode ready.' }
      : redirectTarget.url
        ? { tone: 'info', message: 'Redirect destination ready.' }
        : hasRedirectParam
          ? { tone: 'error', message: redirectTarget.error ?? 'Invalid redirect_to parameter.' }
          : { tone: 'info', message: 'Sign in to manage your profile.' };
  const redirectSubtext =
    mode === 'register' ? account || 'New account' : redirectTarget.url || hasRedirectParam ? redirectTarget.display : 'Profile access';
  const redirectBanner = { status: redirectStatus, subtext: redirectSubtext };

  // While a stored session is being verified, hold the page on a minimal status
  // screen instead of flashing the login form before the redirect resolves.
  if (isCheckingSession) {
    return (
      <div className="relative flex min-h-screen items-center justify-center bg-background px-4 py-12 text-foreground transition-colors">
        <div className="absolute inset-0 z-0 bg-[linear-gradient(to_right,hsl(var(--border)/0.3)_1px,transparent_1px),linear-gradient(to_bottom,hsl(var(--border)/0.3)_1px,transparent_1px)] bg-[size:24px_24px]" />

        <div className="absolute right-4 top-4 z-10 sm:right-6 sm:top-6">
          <ThemeToggle />
        </div>

        <main className="z-10 flex w-full max-w-lg flex-col gap-6">
          <StatusBanner status={{ tone: 'info', message: 'Checking your session...' }} />
        </main>
      </div>
    );
  }

  return (
    <div className="relative flex min-h-screen items-center justify-center bg-background px-4 py-12 text-foreground transition-colors">
      <div className="absolute inset-0 z-0 bg-[linear-gradient(to_right,hsl(var(--border)/0.3)_1px,transparent_1px),linear-gradient(to_bottom,hsl(var(--border)/0.3)_1px,transparent_1px)] bg-[size:24px_24px]" />

      <div className="absolute right-4 top-4 z-10 sm:right-6 sm:top-6">
        <ThemeToggle />
      </div>

      <main className="z-10 flex w-full max-w-lg flex-col gap-6">
        <div className="space-y-3 text-center">
          <h1 className="flex items-center justify-center gap-2 text-sm font-medium uppercase tracking-widest text-primary font-mono">
            <Lock className="h-4 w-4" />
            <span>
              <LaiskyLink className="text-primary underline-offset-4 hover:underline">Laisky</LaiskyLink> SSO
            </span>
          </h1>
          <Button asChild variant="ghost" size="sm" className="gap-2 text-xs font-mono uppercase tracking-widest">
            <Link to={tokenPath}>
              <Info className="h-4 w-4" />
              Token Details
            </Link>
          </Button>
        </div>

        <Card className="border-border/60 bg-card/80 text-card-foreground shadow-2xl backdrop-blur-xs transition-colors">
          <CardHeader className="space-y-2 border-b border-border/40 pb-6">
            <StatusBanner status={redirectBanner.status} subtext={redirectBanner.subtext} />
          </CardHeader>
          <CardContent className="space-y-6 pt-6">
            {status && <StatusBanner status={status} />}

            <div className="grid grid-cols-2 gap-2 rounded-lg bg-muted p-1">
              <button
                type="button"
                aria-pressed={mode === 'login'}
                className={`rounded-md px-3 py-2 text-sm font-semibold transition-colors ${mode === 'login' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'}`}
                onClick={() => {
                  setMode('login');
                  setLoginMethod('password');
                  setTotpRequired(false);
                  setTotpCode('');
                }}
              >
                Sign in
              </button>
              <button
                type="button"
                aria-pressed={mode === 'register'}
                className={`rounded-md px-3 py-2 text-sm font-semibold transition-colors ${mode === 'register' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'}`}
                onClick={() => {
                  setMode('register');
                  setLoginMethod('password');
                  setTotpRequired(false);
                  setTotpCode('');
                }}
              >
                Register
              </button>
            </div>

            {mode === 'login' && keyLoginEnabled && redirectTarget.url && (
              <SsoAPIKeyPanel target={redirectTarget.url} usernameSession={namedKeySession} sessionGeneration={keySessionGeneration} />
            )}

            {githubOAuthEnabled && (
              <Button
                type="button"
                variant="outline"
                className="w-full h-12 font-bold uppercase tracking-widest font-mono transition-[color,background-color,scale] active:scale-95"
                disabled={!canStartGithub}
                onClick={handleGithubOAuth}
              >
                <GitFork className="mr-2 h-4 w-4" />
                {isGithubSubmitting ? 'Opening GitHub...' : 'Continue with GitHub'}
              </Button>
            )}

            <Button
              type="button"
              variant="outline"
              className="w-full h-12 font-bold uppercase tracking-widest font-mono transition-[color,background-color,scale] active:scale-95"
              disabled={!canStartPasskey}
              onClick={handlePasskeyLogin}
            >
              <KeyRound className="mr-2 h-4 w-4" />
              {isPasskeySubmitting ? 'Waiting for Passkey...' : 'Sign in with Passkey'}
            </Button>

            <form method="post" className="space-y-6" onSubmit={handleSubmit}>
              <div className="space-y-2">
                <label htmlFor="sso-account" className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1">
                  Account ID
                </label>
                <Input
                  id="sso-account"
                  name="account"
                  autoComplete="username"
                  spellCheck={false}
                  autoCapitalize="none"
                  autoCorrect="off"
                  required
                  placeholder="USER_IDENTIFIER"
                  value={account}
                  onChange={(event) => {
                    setAccount(event.target.value);
                    // Changing the account invalidates the pending TOTP step; a
                    // different account may not have TOTP enabled at all.
                    setTotpRequired(false);
                    setTotpCode('');
                    setEmailCode('');
                  }}
                  className="h-12 font-mono transition-colors"
                />
              </div>

              {mode === 'login' && (
                <div className="grid grid-cols-2 gap-2 rounded-lg bg-muted p-1">
                  <button
                    type="button"
                    aria-pressed={loginMethod === 'password'}
                    className={`rounded-md px-3 py-2 text-sm font-semibold transition-colors ${loginMethod === 'password' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'}`}
                    onClick={() => {
                      setLoginMethod('password');
                      setEmailCode('');
                    }}
                  >
                    Password
                  </button>
                  <button
                    type="button"
                    aria-pressed={loginMethod === 'email_code'}
                    className={`rounded-md px-3 py-2 text-sm font-semibold transition-colors ${loginMethod === 'email_code' ? 'bg-background text-foreground shadow-xs' : 'text-muted-foreground hover:text-foreground'}`}
                    onClick={() => {
                      setLoginMethod('email_code');
                      setTotpRequired(false);
                      setTotpCode('');
                    }}
                  >
                    Email Code
                  </button>
                </div>
              )}

              {mode === 'register' && (
                <div className="space-y-2">
                  <label
                    htmlFor="sso-display-name"
                    className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1"
                  >
                    Display Name
                  </label>
                  <Input
                    id="sso-display-name"
                    name="displayName"
                    autoComplete="name"
                    required
                    placeholder="Alice"
                    value={displayName}
                    onChange={(event) => setDisplayName(event.target.value)}
                    className="h-12 transition-colors"
                  />
                </div>
              )}

              {(mode === 'register' || loginMethod === 'password') && (
                <div className="space-y-2">
                  <label
                    htmlFor="sso-password"
                    className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1"
                  >
                    Passphrase
                  </label>
                  <Input
                    id="sso-password"
                    name="password"
                    type="password"
                    autoComplete={mode === 'register' ? 'new-password' : 'current-password'}
                    required
                    placeholder="••••••••••••"
                    value={password}
                    onChange={(event) => setPassword(event.target.value)}
                    className="h-12 font-mono transition-colors"
                  />
                </div>
              )}

              {(mode === 'register' || loginMethod === 'email_code') && (
                <div className="space-y-3">
                  <label
                    htmlFor="sso-email-code"
                    className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1"
                  >
                    Email Code
                  </label>
                  <div className="flex flex-col gap-2 sm:flex-row">
                    <Input
                      id="sso-email-code"
                      name="emailCode"
                      inputMode="numeric"
                      autoComplete="one-time-code"
                      required
                      placeholder="000000"
                      value={emailCode}
                      onChange={(event) => setEmailCode(event.target.value)}
                      className="h-12 font-mono transition-colors"
                    />
                    <Button
                      type="button"
                      variant="outline"
                      className="h-12 sm:w-36"
                      disabled={!canSendEmailCode}
                      onClick={() => void handleSendEmailCode()}
                    >
                      {isEmailCodeSending ? 'Sending...' : 'Send Code'}
                    </Button>
                  </div>
                </div>
              )}

              {mode === 'login' && loginMethod === 'password' && totpRequired && (
                <div className="space-y-2">
                  <label htmlFor="sso-totp" className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1">
                    TOTP Code
                  </label>
                  <p id="sso-totp-hint" className="text-xs text-muted-foreground font-mono pl-1">
                    Enter the 6-digit code from your authenticator app.
                  </p>
                  <Input
                    id="sso-totp"
                    name="totp"
                    inputMode="numeric"
                    autoComplete="one-time-code"
                    placeholder="000000"
                    aria-describedby="sso-totp-hint"
                    required
                    autoFocus
                    value={totpCode}
                    onChange={(event) => setTotpCode(event.target.value)}
                    className="h-12 font-mono transition-colors"
                  />
                </div>
              )}

              {turnstileChallengeRequired && (
                <div className="space-y-2">
                  <span id="sso-security-check-label" className="text-xs font-bold text-muted-foreground font-mono uppercase tracking-widest pl-1">
                    Security Check
                  </span>
                  <div
                    ref={turnstileContainerRef}
                    role="group"
                    aria-labelledby="sso-security-check-label"
                    className="flex min-h-20 items-center justify-center rounded-md border border-input bg-background px-2 py-3 transition-colors"
                  />
                  {turnstileMessage && <p className="text-xs text-muted-foreground font-mono">{turnstileMessage}</p>}
                </div>
              )}

              <Button
                type="submit"
                className="w-full h-12 font-bold uppercase tracking-widest font-mono transition-[color,background-color,scale] active:scale-95"
                disabled={!canSubmit}
              >
                {isSubmitting
                  ? mode === 'login'
                    ? 'Authenticating...'
                    : 'Creating...'
                  : mode === 'login'
                    ? totpRequired
                      ? 'Verify'
                      : 'Login'
                    : 'Create Account'}
                {!isSubmitting && <ArrowRight className="ml-2 h-4 w-4" />}
              </Button>
            </form>
          </CardContent>
        </Card>
      </main>
    </div>
  );
}
