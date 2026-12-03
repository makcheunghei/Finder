import { base, config, request } from "./api";

interface SavedAccount {
  username: string;
  choice?: "password" | "platform";
  credentialID?: string;
}

const accountKey = "finder.accounts:" + base.pathname;
const changeKey = "finder.session:" + base.pathname;
const switchKey = "finder.switch:" + base.pathname;

export function accounts(): SavedAccount[] {
  try {
    const list: unknown = JSON.parse(localStorage.getItem(accountKey) || "[]");
    return Array.isArray(list)
      ? list.filter((a) => typeof a?.username === "string")
      : [];
  } catch {
    return [];
  }
}

export function remember(account: SavedAccount) {
  try {
    const others = accounts().filter((a) => a.username !== account.username);
    localStorage.setItem(
      accountKey,
      JSON.stringify([account, ...others].slice(0, 20)),
    );
  } catch {
    /* Browser storage is optional for login. */
  }
}

export function nextLogin(username?: string) {
  try {
    if (username !== undefined) sessionStorage.setItem(switchKey, username);
    return sessionStorage.getItem(switchKey) || "";
  } catch {
    return "";
  }
}

export function announceSession() {
  try {
    localStorage.setItem(changeKey, crypto.randomUUID());
  } catch {
    /* Storage disabled. */
  }
}

export function watchSessions() {
  const reload = () => {
    window.dispatchEvent(new Event("finder-session-changing"));
    window.location.reload();
  };
  const changed = (event: StorageEvent) => {
    if (event.key === changeKey) reload();
  };
  const restored = (event: PageTransitionEvent) => {
    if (event.persisted) reload();
  };
  window.addEventListener("storage", changed);
  window.addEventListener("pageshow", restored);
  return () => {
    window.removeEventListener("storage", changed);
    window.removeEventListener("pageshow", restored);
  };
}

export async function platformAvailable() {
  if (
    config.passwordAvailable === false ||
    !window.isSecureContext ||
    !window.PublicKeyCredential
  )
    return false;
  try {
    return await PublicKeyCredential.isUserVerifyingPlatformAuthenticatorAvailable();
  } catch {
    return false;
  }
}

function bytes(value: string) {
  return Uint8Array.from(
    atob(value.replace(/-/g, "+").replace(/_/g, "/")),
    (c) => c.charCodeAt(0),
  );
}

function encode(value: ArrayBuffer) {
  return btoa(
    Array.from(new Uint8Array(value), (c) => String.fromCharCode(c)).join(""),
  )
    .replace(/\+/g, "-")
    .replace(/\//g, "_")
    .replace(/=+$/, "");
}

type EncodedDescriptor = Omit<PublicKeyCredentialDescriptor, "id"> & {
  id: string;
};
function descriptors(list?: EncodedDescriptor[]) {
  return list?.map((item) => ({ ...item, id: bytes(item.id) }));
}

type Creation = Omit<
  PublicKeyCredentialCreationOptions,
  "user" | "challenge" | "excludeCredentials"
> & {
  user: Omit<PublicKeyCredentialUserEntity, "id"> & { id: string };
  challenge: string;
  excludeCredentials?: EncodedDescriptor[];
};
type Assertion = Omit<
  PublicKeyCredentialRequestOptions,
  "challenge" | "allowCredentials"
> & {
  challenge: string;
  allowCredentials?: EncodedDescriptor[];
};

export async function registerPlatform(username: string) {
  const { sessionID, publicKey } = await request<{
    sessionID: string;
    publicKey: Creation;
  }>("auth/platform/begin-register", { method: "POST", query: { username } });
  const credential = (await navigator.credentials.create({
    publicKey: {
      ...publicKey,
      challenge: bytes(publicKey.challenge),
      user: { ...publicKey.user, id: bytes(publicKey.user.id) },
      excludeCredentials: descriptors(publicKey.excludeCredentials),
    },
  })) as PublicKeyCredential | null;
  if (!credential) throw Error("未能登記裝置驗證。");
  const response = credential.response as AuthenticatorAttestationResponse;
  const { credentialID } = await request<{ credentialID: string }>(
    "auth/platform/finish-register",
    {
      method: "POST",
      query: { session_id: sessionID },
      json: {
        id: credential.id,
        type: credential.type,
        rawId: encode(credential.rawId),
        authenticatorAttachment: credential.authenticatorAttachment,
        clientExtensionResults: credential.getClientExtensionResults(),
        response: {
          clientDataJSON: encode(response.clientDataJSON),
          attestationObject: encode(response.attestationObject),
          transports: response.getTransports?.(),
        },
      },
    },
  );
  remember({ username, choice: "platform", credentialID });
}

export async function loginPlatform(username: string, renew = false) {
  const query: Record<string, string> = renew ? { reauth: "current" } : {};
  const { sessionID, publicKey } = await request<{
    sessionID: string;
    publicKey: Assertion;
  }>("auth/platform/begin-login", {
    method: "POST",
    query: { username, ...query },
  });
  const credential = (await navigator.credentials.get({
    publicKey: {
      ...publicKey,
      challenge: bytes(publicKey.challenge),
      allowCredentials: descriptors(publicKey.allowCredentials),
    },
  })) as PublicKeyCredential | null;
  if (!credential) throw Error("未能完成裝置驗證。");
  const response = credential.response as AuthenticatorAssertionResponse;
  await request("auth/platform/finish-login", {
    method: "POST",
    query: { session_id: sessionID, ...query },
    json: {
      id: credential.id,
      type: credential.type,
      rawId: encode(credential.rawId),
      authenticatorAttachment: credential.authenticatorAttachment,
      clientExtensionResults: credential.getClientExtensionResults(),
      response: {
        clientDataJSON: encode(response.clientDataJSON),
        authenticatorData: encode(response.authenticatorData),
        signature: encode(response.signature),
        userHandle: response.userHandle && encode(response.userHandle),
      },
    },
  });
  remember({ username, choice: "platform", credentialID: credential.id });
}

export interface AccountLogin {
  username: string;
  setup: boolean;
  changed: () => void | Promise<void>;
}

export function openAccountLogin(login: AccountLogin) {
  window.dispatchEvent(
    new CustomEvent("finder-account-login", { detail: login }),
  );
}
