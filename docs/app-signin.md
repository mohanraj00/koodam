# Browser sign-in for an App

Release: not in a release yet.

The [claim check](apps.md#the-signed-claim-check) reads a bearer token from the `Authorization` header. A browser does not send this header for a page that a person opens. This page puts an OIDC sign-in in front of the check: the Gateway signs the person in, keeps the session in cookies, and sends the token of the session to the check. The check stays the authority. It verifies the token again for each request.

The setup uses the OIDC policy of [Envoy Gateway](https://gateway.envoyproxy.io/) (Apache-2.0), the Gateway API implementation of the kind test. Koodam does not install it, and the chart does not depend on it. A different Gateway API implementation with an OIDC filter can do the same steps. The kind test shows only Envoy Gateway 1.10.0.

The example is the App `desk` in the namespace `library`. It serves `https://desk.example.com`. The issuer is `https://login.example.com`.

## Before you start

- Do the steps of [An App with a public HTTPS address](app-https.md), with the host name `desk.example.com`. The session cookies are `Secure`, so the App needs the HTTPS listener.
- Register a client at the issuer. Its redirect URI is `https://desk.example.com/oauth2/callback`, and its post-logout redirect URI is `https://desk.example.com/`. You get a client ID and a client secret.
- Make sure that the claim check accepts the token that the Gateway sends ([The token of the session](#the-token-of-the-session)).

## The token of the session

The Gateway sends one token of the session to the check. The check verifies `iss`, `aud`, `exp`, `nbf` and the signature with the keys of `apps.claimCheck.jwks`.

| Access token of the issuer | Policy setting | `apps.claimCheck.audience` |
|---|---|---|
| A JWT with the audience of the App, signed with RS256 or ES256 | `forwardAccessToken: true` | The audience of the access token |
| Opaque, or not for the App | `forwardIDToken: {header: Authorization}` | The client ID, which is the audience of the ID token |

Set only one of the two. With neither of them, the Gateway sends no token, and each request gets the status 401 from the check. The kind test shows only `forwardAccessToken`.

The check removes the `Authorization` header, so the `app` container does not get the token in a header. It gets the caller label in `Koodam-Caller`, as for a client with its own token. It also gets the encrypted session cookies ([Limits](#limits)).

## The policy

Put the client secret in a Secret of the namespace of the App, with the key `client-secret`:

```sh
kubectl create secret generic desk-oidc -n library --from-file=client-secret=./client-secret
```

The `SecurityPolicy` targets the route of the endpoint. Koodam gives the route of the endpoint `web` of the App `desk` the name `kd-desk.web`:

```yaml
apiVersion: gateway.envoyproxy.io/v1alpha1
kind: SecurityPolicy
metadata:
  name: desk-signin
  namespace: library
spec:
  targetRefs:
  - group: gateway.networking.k8s.io
    kind: HTTPRoute
    name: kd-desk.web
  oidc:
    provider:
      issuer: https://login.example.com
    clientID: desk
    clientSecret:
      name: desk-oidc
    redirectURL: https://desk.example.com/oauth2/callback
    logoutPath: /logout
    forwardAccessToken: true
    cookieConfig:
      sameSite: Lax
```

Envoy Gateway reads the endpoints from the discovery document of the issuer. Wait until the policy is accepted:

```sh
kubectl get securitypolicy -n library desk-signin \
  -o jsonpath='{.status.ancestors[*].conditions[?(@.type=="Accepted")].status}{"\n"}'
```

The value must be `True`.

## Who gives each control

| Control | Part | Setting |
|---|---|---|
| The sign-in redirect, PKCE and the check of `state` | Envoy | Always on. Envoy keeps the code verifier and a value of `state` in two cookies with the path of the callback and a life of 10 minutes (`codeVerifierTTL`, `csrfTokenTTL`). It sends no OIDC `nonce` to the issuer, so the ID token has no nonce. |
| The cookie attributes | Envoy | `Secure` and `HttpOnly` on each cookie. `SameSite` comes from `cookieConfig.sameSite`. It is not set by default, so set `Lax`. At the callback, Envoy deletes the two cookies of the flow with a cookie that has no attributes. |
| The tokens in the cookies | Envoy | Encrypted by default. Do not set `disableTokenEncryption`. |
| The session time | The issuer | `expires_in` of the token answer. The session cookies have the same life. `defaultTokenTTL` applies only if the answer has no `expires_in`. |
| The refresh of the token | Envoy and the issuer | `refreshToken` is `true` by default. After the access token expires, Envoy gets a new one with the refresh token. If the issuer gives no refresh token, or refuses it, the person signs in again. The refresh cookie has a life of 7 days if the refresh token is not a JWT with `exp` (`defaultRefreshTokenTTL`). |
| The sign-out | Envoy and the issuer | `logoutPath` deletes the cookies. Then Envoy sends the browser to the end session endpoint of the issuer, which ends the session there. The sign-out ends a copy of the cookies only if the issuer also revokes the refresh tokens of the session ([Limits](#limits)). |
| A forged cross-site request | Envoy and the App | With `SameSite=Lax`, a browser sends no session cookie with a cross-site `POST`. The App must change no state on a `GET`. |
| The verification of each request | The claim check | The signature, the issuer, the audience and the time of the token. |
| A request that goes around the sign-in | The NetworkPolicy and the claim check | See [Requests around the sign-in](#requests-around-the-sign-in). |

## Sign out

Send the person to `https://desk.example.com/logout`. Envoy deletes the session cookies, and it sends the browser to the end session endpoint of the issuer with `id_token_hint`, the client ID and `post_logout_redirect_uri`. The issuer ends its session and sends the browser back to `https://desk.example.com/`. That address then gives the sign-in page again.

## Clients that are not a browser

A request with its own bearer token and no session cookie gets a redirect to the sign-in page. The policy does not read the `Authorization` header of the caller. Give a script or a mobile app a second endpoint of the App, with its own host name and no `SecurityPolicy`. The claim check verifies the token of each request of that endpoint.

For the background requests of a page, for example `fetch` calls, a redirect is not useful. `denyRedirect` of the policy gives the status 401 in place of the redirect for the requests that match its headers.

## Requests around the sign-in

The sign-in protects only the routes that the policy targets. The claim check protects each route to the App:

- A route with no `SecurityPolicy` sends no token, so the check gives the status 401.
- A pod of the cluster cannot open a connection to the pods of the App. The NetworkPolicy of the version permits ingress to the App from its check pods only.
- The check pods get ingress from the namespaces of `apps.ingressNamespaces`, and from the gate pod of the version while its [evidence gate](apps.md#the-evidence-gate) is open. A pod of a different namespace cannot open a connection to them. A pod of a namespace in `apps.ingressNamespaces` can send a request to the check with no sign-in, and the check refuses it if it has no valid token. Thus keep only the pods of the Gateway data plane in those namespaces.

A `SecurityPolicy` of Envoy Gateway can also target a `Gateway`, or one listener of it with `sectionName`. Then the sign-in applies to each route of that target. The kind test shows only a policy that targets the route.

## Limits

- **A copied session.** The sign-out deletes the cookies in the browser and ends the session at the issuer. A copy of all the cookies of the browser has the refresh token, and Envoy uses it to get new tokens. Thus the copy stays valid until the issuer refuses its refresh token, not only until its access token expires. The sign-out ends the copy only if the issuer revokes the refresh tokens of the session at the end of the session. OIDC RP-Initiated Logout does not require this, so examine the behavior of your issuer. If your issuer revokes them, give the access token a short life, for example 5 minutes. If it does not, set `refreshToken: false` in the policy. Then a copy stays valid until its access token expires, and the person signs in again after each expiry. The test issuer revokes the refresh tokens at the end of the session. The kind test shows that a copy of all the cookies works after the sign-out, and that it ends when its access token expires.
- **The cookies at the App.** Envoy removes its HMAC cookie, its expiry cookie and its refresh cookie from the request. It sends the access token and the ID token on to the `app` container in their encrypted form, in the cookies `AccessToken-<suffix>` and `IdToken-<suffix>`. The App cannot read them without the encryption key of Envoy Gateway. These two cookies do not give a session: Envoy accepts a session only with a valid HMAC cookie, and the HMAC includes the host name. The kind test shows this. Do not set `cookieDomain` of the policy, because then the HMAC includes the domain in place of the host, and the cookies of one host can then also be valid for the other hosts of that domain. Do not write the `Cookie` header of a request to a log.
- **The code in the access log.** The access log of the Gateway proxy has the path of each request. The path of the callback has the one-time authorization code. The issuer accepts the code only one time and only with the code verifier, which is in an `HttpOnly` cookie of the browser. The kind test found each code of the test in the logs, the events and the status of the cluster that it reads.
- **The token after the sign-out.** The check verifies a token offline. It does not know that the session ended. Thus a token stays valid until `exp`, also after the sign-out.
- **The issuer endpoints.** The issuer must use `https`. Envoy Gateway refuses an issuer with a different scheme. Use `https` for each endpoint of a production issuer.
- **The sign-out address.** The address of the end session endpoint has the ID token in `id_token_hint`. The issuer and each proxy in front of it can write that address to a log.
- **The roles of the App.** The sign-in gives a caller label. The App decides what the caller can do. The check can give it more claims ([Selected claims](apps.md#selected-claims)).

## What the kind test shows

The spec "signs in a browser in front of the claim check, and signs it out" in `test/e2e/app_test.go` uses Envoy Gateway 1.10.0, a test certificate authority and a test issuer in the cluster. The issuer is `test/e2e/testdata/oidc_issuer.py`, a fixture with the Python standard library only. The policy of the test names the authorization endpoint, the token endpoint and the end session endpoint, because the test issuer serves `http` in the cluster and has no discovery document. A Go client with a cookie jar does the steps of a browser. It does not show the `SameSite` behavior of a real browser. The spec shows that:

- a new browser gets the sign-in page of the issuer, and after the sign-in the App gets the caller label of the token, and no `Authorization` header;
- each cookie of the sign-in is `Secure`, `HttpOnly` and `SameSite=Lax`;
- the `app` container gets only the encrypted cookies `AccessToken-<suffix>` and `IdToken-<suffix>`, and these two cookies do not give a session;
- a request with a valid token and no session gets a redirect to the sign-in page;
- the sign-out deletes the cookies, ends the session at the issuer, and ends at the sign-in page;
- a copy of all the cookies of the browser still gets an answer of the App after the sign-out. When the issuer revokes the refresh token at the sign-out, a copy gets the sign-in page after its access token expires;
- a session with no refresh token gets the sign-in page after its token expires, and a session with a refresh token gets a new token one time and stays signed in;
- a pod of the cluster cannot open a connection to the App pod, to the check pod or to their Services;
- no access token, ID token, refresh token or client secret is in a log of a pod, in an event or in the status of the objects of the sign-in;
- after the policy is removed, a request with no token gets the status 401 from the check.
