"use client";

import * as React from "react";

import { CheckIcon, CopyIcon, ExternalLinkIcon, Loader2Icon } from "lucide-react";
import { toast } from "sonner";

import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { api } from "@/lib/api";

// The subscription backend every codex-chatgpt profile talks to. Shown in the
// form only: the server fixes the endpoint and ignores a typed base URL.
export const CODEX_BACKEND_URL = "https://chatgpt.com/backend-api/codex";

// Sign in with ChatGPT for a codex-chatgpt profile. It is a device login: OpenAI
// issues a one-time code that is entered on OpenAI's sign-in page, and this
// component polls until the sign-in completes. The result is handed to the form
// as the profile's key — kept in memory only; the server seals it on save, like
// an API key, and never sends it back.
//
// The labels are plain English on purpose: this add-on stays out of the locale
// dictionaries so that it merges cleanly with upstream.
type PendingLogin = { url: string; code: string; deviceAuthId: string; interval: number; expiresAt: number };

export function CodexSignIn({
  value,
  hint,
  proxy,
  onChange,
}: {
  value: string; // the sign-in blob obtained in this form, "" when none
  hint: string; // label of the stored sign-in when editing a saved profile
  proxy: string;
  onChange: (auth: string) => void;
}) {
  const [login, setLogin] = React.useState<PendingLogin | null>(null);
  const [status, setStatus] = React.useState<"idle" | "starting" | "waiting" | "complete" | "error">("idle");
  const [error, setError] = React.useState("");
  const [signedInAs, setSignedInAs] = React.useState("");
  const [copied, setCopied] = React.useState(false);

  const stop = React.useCallback(() => setLogin(null), []);
  React.useEffect(() => () => stop(), [stop]);

  async function start() {
    setStatus("starting");
    setError("");
    try {
      const r = await api.codexLoginStart(proxy.trim());
      if (!r.ok || !r.login_url || !r.user_code || !r.device_auth_id) {
        throw new Error(r.error ?? "OpenAI did not start the sign-in");
      }
      const pending: PendingLogin = {
        url: r.login_url,
        code: r.user_code,
        deviceAuthId: r.device_auth_id,
        interval: Math.max(1, r.interval ?? 5),
        expiresAt: Date.now() + Math.max(60, r.expires_in ?? 900) * 1000,
      };
      setLogin(pending);
      setStatus("waiting");
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      setStatus("error");
    }
  }

  // One poll per interval while a login is pending. The effect owns the whole
  // chain: each poll schedules the next, and unmounting or a state change
  // cancels it.
  React.useEffect(() => {
    if (!login || status !== "waiting") return;
    let cancelled = false;
    let timer: ReturnType<typeof setTimeout> | undefined;
    const fail = (message: string) => {
      if (cancelled) return;
      setError(message);
      setStatus("error");
      stop();
    };
    const poll = async () => {
      if (Date.now() > login.expiresAt) {
        fail("The sign-in timed out. Start it again and enter the new code.");
        return;
      }
      try {
        const r = await api.codexLoginPoll(login.deviceAuthId, login.code, proxy.trim());
        if (cancelled) return;
        if (!r.ok || r.status === "error") {
          fail(r.error ?? "The sign-in failed");
          return;
        }
        if (r.status === "complete" && r.auth) {
          onChange(r.auth);
          setSignedInAs(r.hint ?? "ChatGPT account");
          setStatus("complete");
          stop();
          return;
        }
      } catch (e) {
        fail(e instanceof Error ? e.message : String(e));
        return;
      }
      timer = setTimeout(poll, login.interval * 1000);
    };
    timer = setTimeout(poll, login.interval * 1000);
    return () => {
      cancelled = true;
      clearTimeout(timer);
    };
  }, [login, status, proxy, onChange, stop]);

  async function copy() {
    if (!login) return;
    try {
      await navigator.clipboard.writeText(login.code);
      setCopied(true);
      setTimeout(() => setCopied(false), 1500);
    } catch {
      toast.error("Could not copy the code; enter it manually.");
    }
  }

  // Editing a saved profile: the form holds no blob, the server keeps the stored one.
  const savedLabel = value ? signedInAs : hint;

  if (status === "waiting" && login) {
    return (
      <div className="grid gap-2 rounded-md border p-3">
        <p className="font-medium text-sm">Waiting for you to sign in…</p>
        <ol className="list-decimal space-y-1 pl-5 text-muted-foreground text-xs">
          <li>
            Open{" "}
            <a
              href={login.url}
              target="_blank"
              rel="noreferrer noopener"
              className="inline-flex items-center gap-1 underline"
            >
              OpenAI's sign-in page <ExternalLinkIcon className="size-3" />
            </a>{" "}
            and sign in with the ChatGPT account of your subscription.
          </li>
          <li>Enter this one-time code there:</li>
        </ol>
        <div className="flex gap-2">
          <Input readOnly value={login.code} className="font-mono" aria-label="Sign-in code" />
          <Button type="button" variant="outline" size="icon" onClick={copy} title="Copy code">
            {copied ? <CheckIcon /> : <CopyIcon />}
          </Button>
          <Button
            type="button"
            variant="ghost"
            onClick={() => {
              stop();
              setStatus("idle");
            }}
          >
            Cancel
          </Button>
        </div>
        <p className="text-muted-foreground text-xs">
          This page checks every {login.interval} seconds. The code expires in 15 minutes.
        </p>
      </div>
    );
  }

  return (
    <div className="grid gap-2">
      <p className="text-muted-foreground text-xs">
        Uses your ChatGPT subscription (Plus, Pro, Business or Enterprise) through OpenAI's Codex service. No API key
        and no per-token billing; the plan's usage limits apply.
      </p>
      <div className="flex flex-wrap items-center gap-2">
        <Button type="button" variant="outline" onClick={start} disabled={status === "starting"}>
          {status === "starting" ? <Loader2Icon className="animate-spin" /> : null}
          {savedLabel ? "Sign in with a different account" : "Sign in with ChatGPT"}
        </Button>
        {value && (
          <Button
            type="button"
            variant="ghost"
            onClick={() => {
              setSignedInAs("");
              onChange("");
            }}
          >
            Remove
          </Button>
        )}
      </div>
      {value && <p className="text-xs">Signed in: {savedLabel}. Save the profile to keep this sign-in.</p>}
      {!value && hint && <p className="text-xs">Saved sign-in: {hint}. Leave it as is to keep it.</p>}
      {status === "error" && <p className="text-destructive text-xs">{error}</p>}
    </div>
  );
}
