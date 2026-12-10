import React, { useCallback, useEffect, useState } from "react";
import type { UrMailPluginContext } from "@urmail/sdk";
import { Badge, Button, Card, CardContent, CardHeader, CardTitle, Input } from "@urmail/ui";

const PLUGIN_ID = "external-mail";
const RPC_BASE = `/api/v1/mailbox/plugins/${PLUGIN_ID}/rpc`;

export interface ExternalAccount {
  id: string;
  provider: string;
  email: string;
  enabled: boolean;
  auth_status: string;
  last_sync_unix?: number;
  last_error?: string;
}

export interface ExternalStatusResponse {
  enabled: boolean;
  supports_unified_inbox: boolean;
  allow_user_binding: boolean;
  max_accounts_per_mailbox: number;
  oauth_providers?: {
    gmail?: boolean;
    msgraph?: boolean;
  };
}

export interface FolderTreeItem {
  name: string;
  name_enc: string;
  delimiter: string;
  unseen?: number;
  total?: number;
  special_use?: string;
  source?: string;
  account_id?: string;
  provider?: string;
  auth_status?: string;
}

export interface MailboxListResponse {
  messages: Record<string, unknown>[];
  total: number;
  limit: number;
  offset: number;
  truncated?: boolean;
  next_page_token?: string;
}

export interface MessageQueryPayload {
  limit?: number;
  cursor?: number;
  pageToken?: string;
  conversations?: boolean;
  sort?: string;
  order?: string;
  q?: string;
  thread?: boolean;
  source?: string;
  unified_inbox?: boolean;
  external_account_id?: string;
  external_folder?: string;
  rpc_path?: string;
  [key: string]: unknown;
}

export interface CompositeMessageRef {
  accountId: string;
  folder: string;
  nativeId: string;
}

export function makeExternalFolderEnc(accountId: string, folder = "INBOX"): string {
  return `external:${encodeURIComponent(accountId)}:${encodeURIComponent(folder)}`;
}

export function parseExternalFolderEnc(folderEnc: string): { accountId: string; folder: string } | null {
  if (!folderEnc || !folderEnc.startsWith("external:")) {
    return null;
  }
  const rest = folderEnc.slice("external:".length);
  const sep = rest.indexOf(":");
  if (sep === -1) {
    return { accountId: decodeURIComponent(rest), folder: "INBOX" };
  }
  return {
    accountId: decodeURIComponent(rest.slice(0, sep)),
    folder: decodeURIComponent(rest.slice(sep + 1)) || "INBOX",
  };
}

export function makeCompositeMessageId(accountId: string, folder: string, nativeId: string): string {
  return `ext:${encodeURIComponent(accountId)}:${encodeURIComponent(folder)}:${nativeId}`;
}

export function parseCompositeMessageId(compositeId: string): CompositeMessageRef | null {
  if (!compositeId || !compositeId.startsWith("ext:")) {
    return null;
  }
  const parts = compositeId.split(":");
  if (parts.length < 4) {
    return null;
  }
  return {
    accountId: decodeURIComponent(parts[1]),
    folder: decodeURIComponent(parts[2]),
    nativeId: parts.slice(3).join(":"),
  };
}

function getActiveLocale(): string {
  if (typeof document !== "undefined" && document.documentElement?.lang) {
    return document.documentElement.lang;
  }
  if (typeof navigator !== "undefined" && navigator.language) {
    return navigator.language;
  }
  return "en";
}

function ExternalMailMessageActions({
  ctx,
  folder,
  message,
}: {
  ctx: UrMailPluginContext;
  folder: string;
  message: Record<string, unknown>;
}) {
  const [busy, setBusy] = useState(false);

  const parsedFolder = parseExternalFolderEnc(folder);
  const compositeRef =
    typeof message.id === "string" ? parseCompositeMessageId(message.id) : null;

  const accountId =
    (typeof message.account_id === "string" && message.account_id) ||
    parsedFolder?.accountId ||
    compositeRef?.accountId ||
    (typeof message.linked_account_id === "number" && message.linked_account_id > 0
      ? String(message.linked_account_id)
      : "");
  const nativeId =
    (typeof message.provider_native_id === "string" ? message.provider_native_id : "") ||
    compositeRef?.nativeId ||
    (message.uid != null ? String(message.uid) : "");

  if (!accountId || !nativeId) {
    return null;
  }

  const msgFlags = Array.isArray(message.flags) ? (message.flags as unknown[]) : [];
  const isRead = Boolean(message.read ?? message.seen ?? msgFlags.includes("\\Seen"));
  const isStarred = Boolean(message.starred ?? message.flagged ?? msgFlags.includes("\\Flagged"));

  const runAction = async (path: string, body: Record<string, unknown>) => {
    setBusy(true);
    try {
      await ctx.api.post(`${RPC_BASE}/accounts/${encodeURIComponent(accountId)}${path}`, body);
      ctx.hooks.doAction("mail.messages.refresh", { folder, accountId, nativeId });
    } finally {
      setBusy(false);
    }
  };

  const handleReply = () => {
    const subject = typeof message.subject === "string" ? message.subject : "";
    const replySubject = subject.toLowerCase().startsWith("re:") ? subject : `Re: ${subject}`;
    ctx.hooks.doAction("mail.compose.open", {
      mode: "reply",
      source: "external-mail",
      externalAccountId: accountId,
      nativeId,
      subject: replySubject,
      inReplyTo: typeof message.message_id === "string" ? message.message_id : undefined,
    });
  };

  return (
    <div className="flex items-center gap-1" data-testid="external-mail-message-actions">
      <Button
        type="button"
        variant="ghost"
        size="sm"
        disabled={busy}
        onClick={() => void runAction("/messages/read", { ids: [nativeId], read: !isRead })}
      >
        {isRead
          ? ctx.i18n.t("plugin.external_mail.ui.mark_unread", "Mark Unread")
          : ctx.i18n.t("plugin.external_mail.ui.mark_read", "Mark Read")}
      </Button>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        disabled={busy}
        onClick={() => void runAction("/messages/star", { ids: [nativeId], starred: !isStarred })}
      >
        {isStarred
          ? ctx.i18n.t("plugin.external_mail.ui.unstar", "Unstar")
          : ctx.i18n.t("plugin.external_mail.ui.star", "Star")}
      </Button>
      <Button type="button" variant="ghost" size="sm" disabled={busy} onClick={handleReply}>
        {ctx.i18n.t("plugin.external_mail.ui.reply", "Reply")}
      </Button>
      <Button
        type="button"
        variant="ghost"
        size="sm"
        disabled={busy}
        onClick={() => void runAction("/messages/delete", { ids: [nativeId] })}
      >
        {ctx.i18n.t("plugin.external_mail.ui.delete_message", "Delete")}
      </Button>
    </div>
  );
}

function ExternalMailSettingsPanel({
  ctx,
  onAccountsChanged,
}: {
  ctx: UrMailPluginContext;
  onAccountsChanged: (accounts: ExternalAccount[]) => void;
}) {
  const [accounts, setAccounts] = useState<ExternalAccount[]>([]);
  const [status, setStatus] = useState<ExternalStatusResponse | null>(null);
  const [loading, setLoading] = useState(true);
  const [listMessage, setListMessage] = useState("");
  const [listError, setListError] = useState(false);

  const [email, setEmail] = useState("");
  const [imapHost, setImapHost] = useState("");
  const [imapPort, setImapPort] = useState("993");
  const [smtpHost, setSmtpHost] = useState("");
  const [smtpPort, setSmtpPort] = useState("465");
  const [username, setUsername] = useState("");
  const [password, setPassword] = useState("");
  const [formMessage, setFormMessage] = useState("");
  const [formError, setFormError] = useState(false);
  const [busy, setBusy] = useState(false);

  const loadData = useCallback(async () => {
    setLoading(true);
    try {
      const [statusRes, acctsRes] = await Promise.all([
        ctx.api.get<ExternalStatusResponse>(`${RPC_BASE}/status`),
        ctx.api.get<{ accounts?: ExternalAccount[] }>(`${RPC_BASE}/accounts`),
      ]);
      const list = acctsRes?.accounts ?? [];
      setStatus(statusRes);
      setAccounts(list);
      onAccountsChanged(list);
    } catch (err) {
      setListError(true);
      setListMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setLoading(false);
    }
  }, [ctx, onAccountsChanged]);

  useEffect(() => {
    void loadData();
  }, [loadData]);

  const buildImapPayload = () => ({
    provider: "generic_imap_smtp",
    email: email.trim(),
    imap_host: imapHost.trim(),
    imap_port: Number(imapPort) || 993,
    imap_tls_mode: "tls",
    smtp_host: smtpHost.trim(),
    smtp_port: Number(smtpPort) || 465,
    smtp_tls_mode: "tls",
    username: username.trim(),
    password,
  });

  const handleStartOAuth = async (provider: "gmail" | "msgraph") => {
    setListError(false);
    setListMessage(ctx.i18n.t("plugin.external_mail.ui.starting_oauth", "Starting OAuth flow..."));
    try {
      const res = await ctx.api.post<{ auth_url?: string }>(`${RPC_BASE}/oauth/start`, { provider });
      if (!res?.auth_url || !/^https:\/\//i.test(res.auth_url)) {
        setListError(true);
        setListMessage(
          ctx.i18n.t("plugin.external_mail.ui.oauth_url_unavailable", "OAuth authorization URL unavailable."),
        );
        return;
      }
      window.open(res.auth_url, "_blank", "noopener,noreferrer");
      setListMessage("");
    } catch (err) {
      setListError(true);
      setListMessage(err instanceof Error ? err.message : String(err));
    }
  };

  const handleSyncAccount = async (accountId: string) => {
    setListError(false);
    setListMessage(ctx.i18n.t("plugin.external_mail.ui.syncing", "Syncing..."));
    try {
      await ctx.api.post(`${RPC_BASE}/accounts/${encodeURIComponent(accountId)}/sync`, {});
      setListMessage(ctx.i18n.t("plugin.external_mail.ui.sync_done", "Sync complete."));
      await loadData();
    } catch (err) {
      setListError(true);
      setListMessage(err instanceof Error ? err.message : String(err));
    }
  };

  const handleRemoveAccount = async (accountId: string) => {
    setListError(false);
    try {
      await ctx.api.request(`${RPC_BASE}/accounts/${encodeURIComponent(accountId)}`, {
        method: "DELETE",
      });
      await loadData();
    } catch (err) {
      setListError(true);
      setListMessage(err instanceof Error ? err.message : String(err));
    }
  };

  const handleTestConnection = async () => {
    setBusy(true);
    setFormError(false);
    setFormMessage(ctx.i18n.t("plugin.external_mail.ui.testing_connection", "Testing connection..."));
    try {
      await ctx.api.post(`${RPC_BASE}/accounts/test`, buildImapPayload());
      setFormMessage(ctx.i18n.t("plugin.external_mail.ui.connection_succeeded", "Connection succeeded."));
    } catch (err) {
      setFormError(true);
      setFormMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  const handleAddAccount = async (e: React.FormEvent) => {
    e.preventDefault();
    setBusy(true);
    setFormError(false);
    setFormMessage(ctx.i18n.t("plugin.external_mail.ui.adding_account", "Adding account..."));
    try {
      await ctx.api.post(`${RPC_BASE}/accounts`, buildImapPayload());
      setPassword("");
      setFormMessage(ctx.i18n.t("plugin.external_mail.ui.account_added_status", "Account added."));
      await loadData();
    } catch (err) {
      setFormError(true);
      setFormMessage(err instanceof Error ? err.message : String(err));
    } finally {
      setBusy(false);
    }
  };

  return (
    <div className="space-y-4" data-testid="external-mail-settings-panel">
      <Card>
        <CardHeader className="flex flex-row items-center justify-between gap-2">
          <CardTitle className="text-base">
            {ctx.i18n.t("plugin.external_mail.ui.connected_accounts", "Connected External Accounts")}
          </CardTitle>
          <div className="flex items-center gap-2">
            {status?.oauth_providers?.gmail && (
              <Button type="button" size="sm" onClick={() => void handleStartOAuth("gmail")}>
                {ctx.i18n.t("plugin.external_mail.ui.connect_gmail", "Connect Gmail")}
              </Button>
            )}
            {status?.oauth_providers?.msgraph && (
              <Button type="button" size="sm" onClick={() => void handleStartOAuth("msgraph")}>
                {ctx.i18n.t("plugin.external_mail.ui.connect_msgraph", "Connect Outlook / M365")}
              </Button>
            )}
          </div>
        </CardHeader>
        <CardContent className="space-y-2">
          {loading ? (
            <p className="text-xs text-[var(--um-ink-secondary)]">
              {ctx.i18n.t("plugin.external_mail.ui.loading", "Loading...")}
            </p>
          ) : accounts.length === 0 ? (
            <p className="text-xs text-[var(--um-ink-secondary)]">
              {ctx.i18n.t("plugin.external_mail.ui.no_accounts", "No external accounts connected yet.")}
            </p>
          ) : (
            accounts.map((acct) => (
              <div
                key={acct.id}
                className="flex items-center justify-between gap-3 rounded-md border border-[var(--um-border)] p-3"
              >
                <div className="min-w-0">
                  <div className="truncate text-sm font-medium">{acct.email || acct.id}</div>
                  <div className="flex items-center gap-2 text-xs text-[var(--um-ink-secondary)]">
                    <span>{acct.provider}</span>
                    <Badge variant={acct.auth_status === "ok" ? "secondary" : "destructive"}>
                      {acct.auth_status === "ok"
                        ? ctx.i18n.t("plugin.external_mail.status.ok", "Connected")
                        : acct.auth_status === "reauth_required"
                          ? ctx.i18n.t("plugin.external_mail.status.reauth_required", "Re-authentication required")
                          : ctx.i18n.t("plugin.external_mail.status.error", "Sync error")}
                    </Badge>
                  </div>
                </div>
                <div className="flex items-center gap-2 shrink-0">
                  <Button
                    type="button"
                    variant="outline"
                    size="sm"
                    onClick={() => void handleSyncAccount(acct.id)}
                  >
                    {ctx.i18n.t("plugin.external_mail.ui.sync", "Sync")}
                  </Button>
                  <Button
                    type="button"
                    variant="destructive"
                    size="sm"
                    onClick={() => void handleRemoveAccount(acct.id)}
                  >
                    {ctx.i18n.t("plugin.external_mail.ui.remove", "Remove")}
                  </Button>
                </div>
              </div>
            ))
          )}
          {listMessage && (
            <p className={`text-xs ${listError ? "text-destructive" : "text-[var(--um-ink-secondary)]"}`}>
              {listMessage}
            </p>
          )}
        </CardContent>
      </Card>

      {status?.allow_user_binding !== false && (
        <Card>
          <CardHeader>
            <CardTitle className="text-base">
              {ctx.i18n.t("plugin.external_mail.ui.add_imap_account", "Add IMAP / SMTP Account")}
            </CardTitle>
          </CardHeader>
          <CardContent>
            <form className="space-y-3" onSubmit={(e) => void handleAddAccount(e)}>
              <div>
                <label className="mb-1 block text-xs font-medium">
                  {ctx.i18n.t("plugin.external_mail.ui.email_address", "Email Address")}
                </label>
                <Input
                  type="email"
                  value={email}
                  onChange={(e) => setEmail(e.target.value)}
                  placeholder={ctx.i18n.t("plugin.external_mail.ui.email_placeholder", "user@example.com")}
                  required
                />
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <div className="sm:col-span-2">
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.imap_host", "IMAP Host")}
                  </label>
                  <Input value={imapHost} onChange={(e) => setImapHost(e.target.value)} required />
                </div>
                <div>
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.imap_port", "IMAP Port")}
                  </label>
                  <Input
                    type="number"
                    value={imapPort}
                    onChange={(e) => setImapPort(e.target.value)}
                    required
                  />
                </div>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-3">
                <div className="sm:col-span-2">
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.smtp_host", "SMTP Host")}
                  </label>
                  <Input value={smtpHost} onChange={(e) => setSmtpHost(e.target.value)} required />
                </div>
                <div>
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.smtp_port", "SMTP Port")}
                  </label>
                  <Input
                    type="number"
                    value={smtpPort}
                    onChange={(e) => setSmtpPort(e.target.value)}
                    required
                  />
                </div>
              </div>
              <div className="grid grid-cols-1 gap-3 sm:grid-cols-2">
                <div>
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.username", "Username")}
                  </label>
                  <Input value={username} onChange={(e) => setUsername(e.target.value)} required />
                </div>
                <div>
                  <label className="mb-1 block text-xs font-medium">
                    {ctx.i18n.t("plugin.external_mail.ui.password", "Password / App Password")}
                  </label>
                  <Input
                    type="password"
                    value={password}
                    onChange={(e) => setPassword(e.target.value)}
                    required
                  />
                </div>
              </div>
              <div className="flex items-center gap-2 pt-1">
                <Button type="button" variant="outline" disabled={busy} onClick={() => void handleTestConnection()}>
                  {ctx.i18n.t("plugin.external_mail.ui.test_connection", "Test Connection")}
                </Button>
                <Button type="submit" disabled={busy}>
                  {ctx.i18n.t("plugin.external_mail.ui.add_account", "Add Account")}
                </Button>
              </div>
              {formMessage && (
                <p className={`text-xs ${formError ? "text-destructive" : "text-[var(--um-ink-secondary)]"}`}>
                  {formMessage}
                </p>
              )}
            </form>
          </CardContent>
        </Card>
      )}
    </div>
  );
}

function ExternalUnifiedInboxNavItem({
  ctx,
  regionCtx,
  getAccounts,
}: {
  ctx: UrMailPluginContext;
  regionCtx: Record<string, unknown>;
  getAccounts: () => ExternalAccount[];
}) {
  const [accounts, setAccounts] = useState<ExternalAccount[]>(() => getAccounts());
  useEffect(() => {
    setAccounts(getAccounts());
    return ctx.hooks.addAction("mail.accounts.changed", () => {
      setAccounts(getAccounts());
    });
  }, [ctx, getAccounts]);

  if (accounts.length === 0) return null;
  const activeFolder = String(regionCtx.activeFolder ?? "");
  const isCollapsed = Boolean(regionCtx.isCollapsed);
  const onSelectFolder = regionCtx.onSelectFolder as ((folder: string) => void) | undefined;
  const isActive = activeFolder === "__unified_inbox__";
  const label = ctx.i18n.t("plugin.external_mail.ui.unified_inbox", "Unified Inbox");

  return (
    <button
      type="button"
      data-testid="ext-unified-inbox-btn"
      onClick={() => onSelectFolder?.("__unified_inbox__")}
      title={label}
      className={[
        "w-full flex items-center gap-2 rounded-md px-3 py-2 text-xs font-medium transition-colors",
        isCollapsed ? "justify-center px-2" : "justify-start",
        isActive
          ? "bg-[var(--um-row-selected)] text-[var(--um-ink)]"
          : "text-[var(--um-ink-secondary)] hover:bg-[var(--um-row-hover)] hover:text-[var(--um-ink)]",
      ].join(" ")}
    >
      <svg
        xmlns="http://www.w3.org/2000/svg"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        strokeWidth={2}
        strokeLinecap="round"
        strokeLinejoin="round"
        className="w-4 h-4 shrink-0"
        aria-hidden="true"
      >
        <path d="m12.83 2.18a2 2 0 0 0-1.66 0L2.6 6.08a1 1 0 0 0 0 1.83l8.58 3.91a2 2 0 0 0 1.66 0l8.58-3.9a1 1 0 0 0 0-1.83Z" />
        <path d="m22 17.65-9.17 4.16a2 2 0 0 1-1.66 0L2 17.65" />
        <path d="m22 12.65-9.17 4.16a2 2 0 0 1-1.66 0L2 12.65" />
      </svg>
      {!isCollapsed && <span className="truncate">{label}</span>}
    </button>
  );
}

interface ExternalAccountFolder {
  id: string;
  name: string;
  special_use?: string;
  unread_count?: number;
}

function resolveExternalFolderMeta(
  id: string,
  name: string,
  specialUse: string | undefined,
  t: UrMailPluginContext["i18n"]["t"],
): { label: string; rank: number } {
  const su = (specialUse ?? "").trim().toLowerCase();
  const normId = id.trim().toUpperCase();
  const normName = name.trim().toUpperCase();
  const match = (candidates: string[]) =>
    candidates.includes(normId) || candidates.includes(normName);

  if (su === "\\inbox" || match(["INBOX"])) {
    return { label: t("plugin.external_mail.folder.inbox", "Inbox"), rank: 1 };
  }
  if (su === "\\flagged" || match(["STARRED", "FLAGGED"])) {
    return { label: t("plugin.external_mail.folder.starred", "Starred"), rank: 2 };
  }
  if (match(["IMPORTANT"])) {
    return { label: t("plugin.external_mail.folder.important", "Important"), rank: 3 };
  }
  if (su === "\\drafts" || match(["DRAFT", "DRAFTS"])) {
    return { label: t("plugin.external_mail.folder.drafts", "Drafts"), rank: 4 };
  }
  if (su === "\\sent" || match(["SENT", "SENT MESSAGES", "SENT ITEMS", "SENT MAIL"])) {
    return { label: t("plugin.external_mail.folder.sent", "Sent"), rank: 5 };
  }
  if (su === "\\archive" || su === "\\all" || match(["ARCHIVE", "ALL MAIL"])) {
    return { label: t("plugin.external_mail.folder.archive", "Archive"), rank: 6 };
  }
  if (su === "\\junk" || match(["SPAM", "JUNK", "JUNK EMAIL"])) {
    return { label: t("plugin.external_mail.folder.spam", "Spam"), rank: 7 };
  }
  if (su === "\\trash" || match(["TRASH", "DELETED MESSAGES", "DELETED ITEMS"])) {
    return { label: t("plugin.external_mail.folder.trash", "Trash"), rank: 8 };
  }
  if (match(["CATEGORY_PERSONAL"])) {
    return { label: t("plugin.external_mail.folder.category_personal", "Primary"), rank: 20 };
  }
  if (match(["CATEGORY_SOCIAL"])) {
    return { label: t("plugin.external_mail.folder.category_social", "Social"), rank: 21 };
  }
  if (match(["CATEGORY_PROMOTIONS"])) {
    return { label: t("plugin.external_mail.folder.category_promotions", "Promotions"), rank: 22 };
  }
  if (match(["CATEGORY_UPDATES"])) {
    return { label: t("plugin.external_mail.folder.category_updates", "Updates"), rank: 23 };
  }
  if (match(["CATEGORY_FORUMS"])) {
    return { label: t("plugin.external_mail.folder.category_forums", "Forums"), rank: 24 };
  }
  return { label: name || id, rank: 50 };
}

function ExternalAccountsNavSection({
  ctx,
  regionCtx,
  getAccounts,
}: {
  ctx: UrMailPluginContext;
  regionCtx: Record<string, unknown>;
  getAccounts: () => ExternalAccount[];
}) {
  const [accounts, setAccounts] = useState<ExternalAccount[]>(() => getAccounts());
  const [sectionOpen, setSectionOpen] = useState(true);
  const [expandedIds, setExpandedIds] = useState<Record<string, boolean>>({});
  const [foldersByAccount, setFoldersByAccount] = useState<Record<string, ExternalAccountFolder[]>>({});

  useEffect(() => {
    setAccounts(getAccounts());
    return ctx.hooks.addAction("mail.accounts.changed", () => {
      setAccounts(getAccounts());
    });
  }, [ctx, getAccounts]);

  const isCollapsed = Boolean(regionCtx.isCollapsed);
  if (isCollapsed || accounts.length === 0) return null;

  const activeFolder = String(regionCtx.activeFolder ?? "");
  const onSelectFolder = regionCtx.onSelectFolder as ((folder: string) => void) | undefined;

  const toggleAccount = async (acct: ExternalAccount) => {
    const nextOpen = !expandedIds[acct.id];
    setExpandedIds((prev) => ({ ...prev, [acct.id]: nextOpen }));
    if (nextOpen && !foldersByAccount[acct.id]) {
      try {
        const res = await ctx.api.get<{
          folders?: Array<{
            id?: string;
            name?: string;
            path?: string;
            special_use?: string;
            unread_count?: number;
          }>;
        }>(`${RPC_BASE}/accounts/${encodeURIComponent(acct.id)}/folders`);
        const items: ExternalAccountFolder[] = (res?.folders ?? [])
          .map((f) => {
            const id = String(f.id ?? f.path ?? f.name ?? "").trim();
            const name = String(f.name ?? f.path ?? f.id ?? "").trim();
            return {
              id,
              name: name || id,
              special_use: f.special_use,
              unread_count: typeof f.unread_count === "number" ? f.unread_count : undefined,
            };
          })
          .filter((f) => Boolean(f.id));
        setFoldersByAccount((prev) => ({
          ...prev,
          [acct.id]: items.length > 0 ? items : [{ id: "INBOX", name: "INBOX", special_use: "\\Inbox" }],
        }));
      } catch {
        setFoldersByAccount((prev) => ({
          ...prev,
          [acct.id]: [{ id: "INBOX", name: "INBOX", special_use: "\\Inbox" }],
        }));
      }
    }
  };

  return (
    <div
      data-testid="external-mail-accounts-nav"
      className="mt-4 pt-3 border-t border-[var(--um-border)] space-y-1"
    >
      <button
        type="button"
        onClick={() => setSectionOpen((o) => !o)}
        className="w-full px-2 pb-1 flex items-center justify-between text-xs font-medium text-[var(--um-ink-secondary)] hover:text-[var(--um-ink)]"
      >
        <span className="truncate">
          {ctx.i18n.t("plugin.external_mail.ui.external_accounts", "External Accounts")}
        </span>
        <span className="text-[10px]">{sectionOpen ? "▾" : "▸"}</span>
      </button>
      {sectionOpen && (
        <div className="space-y-0.5">
          {accounts.map((acct) => {
            const isExpanded = Boolean(expandedIds[acct.id]);
            const rawFolders = foldersByAccount[acct.id] ?? [
              { id: "INBOX", name: "INBOX", special_use: "\\Inbox" },
            ];
            const acctFolders = rawFolders
              .map((f) => ({
                ...f,
                ...resolveExternalFolderMeta(f.id, f.name, f.special_use, ctx.i18n.t),
              }))
              .sort((a, b) => (a.rank !== b.rank ? a.rank - b.rank : a.label.localeCompare(b.label)));
            return (
              <div key={acct.id} className="space-y-0.5">
                <button
                  type="button"
                  onClick={() => void toggleAccount(acct)}
                  className="w-full flex items-center justify-between gap-1.5 rounded-md px-2.5 py-1.5 text-xs text-[var(--um-ink-secondary)] hover:bg-[var(--um-row-hover)] hover:text-[var(--um-ink)]"
                >
                  <span className="truncate font-medium">{acct.email || acct.id}</span>
                  <span className="text-[10px] shrink-0">{isExpanded ? "▾" : "▸"}</span>
                </button>
                {isExpanded && (
                  <div className="pl-3 space-y-0.5">
                    {acctFolders.map((folder) => {
                      const enc = makeExternalFolderEnc(acct.id, folder.id);
                      const isActive = activeFolder === enc;
                      return (
                        <button
                          key={enc}
                          type="button"
                          onClick={() => onSelectFolder?.(enc)}
                          title={folder.label}
                          className={[
                            "w-full flex items-center justify-between gap-2 rounded-md px-2.5 py-1 text-xs transition-colors",
                            isActive
                              ? "bg-[var(--um-row-selected)] text-[var(--um-ink)] font-medium"
                              : "text-[var(--um-ink-secondary)] hover:bg-[var(--um-row-hover)] hover:text-[var(--um-ink)]",
                          ].join(" ")}
                        >
                          <span className="truncate">{folder.label}</span>
                          {typeof folder.unread_count === "number" && folder.unread_count > 0 && (
                            <span className="text-[10px] font-medium tabular-nums opacity-75">
                              {folder.unread_count}
                            </span>
                          )}
                        </button>
                      );
                    })}
                  </div>
                )}
              </div>
            );
          })}
        </div>
      )}
    </div>
  );
}

function ExternalMailShellNavItem({
  ctx,
  context,
}: {
  ctx: UrMailPluginContext;
  context?: Record<string, unknown>;
}) {
  const isExpanded = Boolean(context?.isExpanded);
  const label = ctx.i18n.t("plugin.external-mail.name", "External Mail");
  const isActive = (ctx.router.getCurrentPath?.() ?? "").startsWith("/workspace/apps/external-mail");

  const handleClick = () => {
    ctx.router.navigate("/workspace/apps/external-mail");
    if (typeof context?.onNavigate === "function") {
      (context.onNavigate as () => void)();
    }
  };

  return (
    <button
      type="button"
      onClick={handleClick}
      aria-label={label}
      title={label}
      data-testid="external-mail-nav-item"
      className={
        isExpanded
          ? [
              "flex w-full items-center gap-2.5 rounded-md px-2.5 py-1.5 text-xs font-medium transition-colors",
              isActive
                ? "bg-accent text-accent-foreground shadow-sm"
                : "text-muted-foreground hover:bg-muted hover:text-foreground",
            ].join(" ")
          : [
              "flex h-9 w-9 items-center justify-center rounded-md transition-colors",
              isActive
                ? "bg-accent text-accent-foreground shadow-sm"
                : "text-muted-foreground hover:bg-muted hover:text-foreground",
            ].join(" ")
      }
    >
      <svg
        xmlns="http://www.w3.org/2000/svg"
        viewBox="0 0 24 24"
        fill="none"
        stroke="currentColor"
        strokeWidth={2}
        strokeLinecap="round"
        strokeLinejoin="round"
        className="h-4 w-4 shrink-0"
        aria-hidden="true"
      >
        <rect width="20" height="16" x="2" y="4" rx="2" />
        <path d="m22 7-8.97 5.7a1.94 1.94 0 0 1-2.06 0L2 7" />
      </svg>
      {isExpanded && <span className="truncate">{label}</span>}
    </button>
  );
}

export function activate(ctx: UrMailPluginContext): () => void {
  let cachedAccounts: ExternalAccount[] = [];
  let nextSyntheticUid = 900_000_000;
  const MAX_MESSAGE_REFS = 2000;
  const messageRefByUid = new Map<number, { accountId: string; externalId: string; folder: string }>();
  const uidByKey = new Map<string, number>();

  const normalizeFlags = (msg: Record<string, unknown>): string[] => {
    const flags = Array.isArray(msg.flags) ? [...(msg.flags as string[])] : [];
    if ((msg.read === true || msg.seen === true) && !flags.includes("\\Seen")) {
      flags.push("\\Seen");
    }
    if ((msg.starred === true || msg.flagged === true) && !flags.includes("\\Flagged")) {
      flags.push("\\Flagged");
    }
    return flags;
  };

  const rememberMessageRef = (uid: number, ref: { accountId: string; externalId: string; folder: string }) => {
    const key = `${ref.accountId}\0${ref.externalId}`;
    const existingUid = uidByKey.get(key);
    if (existingUid !== undefined && existingUid !== uid) {
      messageRefByUid.delete(existingUid);
    }
    if (messageRefByUid.has(uid)) {
      const prev = messageRefByUid.get(uid);
      if (prev) {
        uidByKey.delete(`${prev.accountId}\0${prev.externalId}`);
      }
      messageRefByUid.delete(uid);
    }
    messageRefByUid.set(uid, ref);
    uidByKey.set(key, uid);
    while (messageRefByUid.size > MAX_MESSAGE_REFS) {
      const oldest = messageRefByUid.entries().next();
      if (oldest.done) break;
      const [oldestUid, oldestRef] = oldest.value;
      messageRefByUid.delete(oldestUid);
      uidByKey.delete(`${oldestRef.accountId}\0${oldestRef.externalId}`);
    }
  };

  const registerMessageRefs = (
    msgs: Record<string, unknown>[],
    fallbackAccountId?: string,
    fallbackFolder = "INBOX",
  ): Record<string, unknown>[] =>
    msgs.map((msg) => {
      const accountId = String(msg.account_id ?? fallbackAccountId ?? "");
      const externalId = String(msg.provider_native_id ?? msg.id ?? "");
      const folder = String(msg.folder ?? fallbackFolder);
      const key = accountId && externalId ? `${accountId}\0${externalId}` : "";
      let uid = typeof msg.uid === "number" && Number.isFinite(msg.uid) ? msg.uid : NaN;
      if (!Number.isFinite(uid) && key) {
        const mapped = uidByKey.get(key);
        if (mapped !== undefined) {
          uid = mapped;
        }
      }
      if (!Number.isFinite(uid)) {
        uid = ++nextSyntheticUid;
      }
      if (accountId && externalId) {
        rememberMessageRef(uid, { accountId, externalId, folder });
      }
      const { thread_id: rawThreadId, ...rest } = msg;
      const flags = normalizeFlags(msg);
      return {
        ...rest,
        ...(typeof rawThreadId === "string" && rawThreadId ? { external_thread_id: rawThreadId } : {}),
        uid,
        account_id: accountId,
        provider_native_id: externalId || undefined,
        from: Array.isArray(msg.from) ? msg.from : [],
        size: typeof msg.size === "number" ? msg.size : typeof msg.size_bytes === "number" ? msg.size_bytes : 0,
        preview: typeof msg.preview === "string" ? msg.preview : typeof msg.snippet === "string" ? msg.snippet : undefined,
        flags,
        source: PLUGIN_ID,
      };
    });

  const locale = getActiveLocale();
  void ctx.i18n.load(locale).catch(() => {});
  const getAccounts = () => cachedAccounts;

  const refreshAccounts = async () => {
    try {
      const res = await ctx.api.get<{ accounts?: ExternalAccount[] }>(`${RPC_BASE}/accounts`);
      cachedAccounts = res?.accounts ?? [];
      ctx.hooks.doAction("mail.accounts.changed", { source: PLUGIN_ID, accounts: cachedAccounts });
    } catch {
      // Keep existing cache on transient network errors.
    }
  };
  void refreshAccounts();

  ctx.regions.register("workspace.mail.top.nav", {
    id: "external-mail-unified-inbox",
    priority: 10,
    render: (regionCtx) => (
      <ExternalUnifiedInboxNavItem
        ctx={ctx}
        regionCtx={regionCtx}
        getAccounts={getAccounts}
      />
    ),
  });

  ctx.regions.register("workspace.mail.accounts.nav", {
    id: "external-mail-accounts-section",
    priority: 10,
    render: (regionCtx) => (
      <ExternalAccountsNavSection
        ctx={ctx}
        regionCtx={regionCtx}
        getAccounts={getAccounts}
      />
    ),
  });

  ctx.regions.register("workspace.shell.nav", {
    id: "external-mail-nav",
    priority: 30,
    render: (regionCtx) => (
      <ExternalMailShellNavItem ctx={ctx} context={regionCtx} />
    ),
  });

  ctx.hooks.addFilter<string>(
    "mail.folder.display_name",
    (current, rawContext) => {
      const context = (rawContext ?? {}) as { activeFolder?: string };
      const activeFolder = context.activeFolder ?? "";
      if (activeFolder === "__unified_inbox__") {
        return ctx.i18n.t("plugin.external_mail.ui.unified_inbox", "Unified Inbox");
      }
      const parsed = parseExternalFolderEnc(activeFolder);
      if (parsed) {
        const acct = cachedAccounts.find((a) => a.id === parsed.accountId);
        const acctLabel = acct?.email || parsed.accountId;
        const folderMeta = resolveExternalFolderMeta(parsed.folder, parsed.folder, undefined, ctx.i18n.t);
        return `${acctLabel} · ${folderMeta.label}`;
      }
      return current;
    },
    20,
  );

  ctx.hooks.addFilter<MessageQueryPayload>(
    "mail.messages.query",
    (query, rawContext) => {
      const context = (rawContext ?? {}) as { activeFolder?: string };
      const activeFolder = context.activeFolder ?? "";
      if (activeFolder === "__unified_inbox__") {
        return {
          ...query,
          source: PLUGIN_ID,
          unified_inbox: true,
          rpc_path: `${RPC_BASE}/unified-inbox`,
        };
      }
      const parsed = parseExternalFolderEnc(activeFolder);
      if (parsed) {
        return {
          ...query,
          source: PLUGIN_ID,
          unified_inbox: false,
          external_account_id: parsed.accountId,
          external_folder: parsed.folder,
          rpc_path: `${RPC_BASE}/accounts/${encodeURIComponent(parsed.accountId)}/messages`,
        };
      }
      return query;
    },
    20,
  );

  ctx.hooks.addFilterAsync<MailboxListResponse | null>(
    "mail.messages.fetcher",
    async (current, rawArgs) => {
      if (current != null) {
        return current;
      }
      const args = (rawArgs ?? {}) as {
        activeFolder?: string;
        activeQuery?: string;
        pageParam?: number | string;
        signal?: AbortSignal;
      };
      const activeFolder = args.activeFolder ?? "";
      const limit = 50;

      if (activeFolder === "__unified_inbox__") {
        const offset =
          typeof args.pageParam === "number" && args.pageParam > 0
            ? args.pageParam
            : typeof args.pageParam === "string" && /^\d+$/.test(args.pageParam)
              ? Number(args.pageParam)
              : 0;
        const params = new URLSearchParams({
          limit: String(limit),
          offset: String(offset),
        });
        if (args.activeQuery) {
          params.set("q", args.activeQuery);
        }
        const res = await ctx.api.request<{
          messages?: Record<string, unknown>[];
          total?: number;
          has_more?: boolean;
        }>(`${RPC_BASE}/unified-inbox?${params.toString()}`, {
          method: "GET",
          signal: args.signal,
        });
        const rawMessages = Array.isArray(res?.messages) ? res.messages : [];
        const messages = registerMessageRefs(rawMessages);
        const total = typeof res?.total === "number" ? res.total : messages.length;
        const hasMore = Boolean(res?.has_more);
        return {
          messages,
          total,
          limit,
          offset,
          truncated: hasMore,
          next_page_token: hasMore ? String(offset + messages.length) : undefined,
        };
      }

      const parsed = parseExternalFolderEnc(activeFolder);
      if (!parsed) {
        return current;
      }

      const offset =
        typeof args.pageParam === "number" && args.pageParam > 0 ? args.pageParam : 0;
      const params = new URLSearchParams({
        folder: parsed.folder,
        limit: String(limit),
      });
      if (args.activeQuery) {
        params.set("q", args.activeQuery);
      }
      if (typeof args.pageParam === "string" && args.pageParam.length > 0) {
        params.set("cursor", args.pageParam);
      } else if (offset > 0) {
        params.set("offset", String(offset));
      }

      const res = await ctx.api.request<{
        messages?: Record<string, unknown>[];
        total?: number;
        next_cursor?: string;
      }>(
        `${RPC_BASE}/accounts/${encodeURIComponent(parsed.accountId)}/messages?${params.toString()}`,
        {
          method: "GET",
          signal: args.signal,
        },
      );
      const rawMessages = Array.isArray(res?.messages) ? res.messages : [];
      const messages = registerMessageRefs(rawMessages, parsed.accountId, parsed.folder);
      const total = typeof res?.total === "number" ? res.total : messages.length;
      const nextCursor = typeof res?.next_cursor === "string" ? res.next_cursor : "";
      return {
        messages,
        total,
        limit,
        offset,
        truncated: Boolean(nextCursor),
        next_page_token: nextCursor || undefined,
      };
    },
    20,
  );

  ctx.hooks.addFilterAsync<Record<string, unknown> | null>(
    "mail.message.reader",
    async (current, rawArgs) => {
      if (current != null) {
        return current;
      }
      const args = (rawArgs ?? {}) as {
        activeFolder?: string;
        folder?: string;
        uid?: number;
        signal?: AbortSignal;
      };
      const activeFolder = args.activeFolder ?? args.folder ?? "";
      const parsed = parseExternalFolderEnc(activeFolder);
      const isExternalFolder = activeFolder === "__unified_inbox__" || Boolean(parsed);
      if (!isExternalFolder || typeof args.uid !== "number") {
        return current;
      }
      const ref = messageRefByUid.get(args.uid);
      const accountId = ref?.accountId ?? parsed?.accountId;
      const externalId = ref?.externalId ?? "";
      if (!accountId || !externalId) {
        return current;
      }
      const res = await ctx.api.request<{ message?: Record<string, unknown> }>(
        `${RPC_BASE}/accounts/${encodeURIComponent(accountId)}/messages/${encodeURIComponent(externalId)}`,
        { method: "GET", signal: args.signal },
      );
      const detail = res?.message;
      if (!detail) {
        return current;
      }
      const { thread_id: rawThreadId, ...detailRest } = detail;
      const flags = normalizeFlags(detail);
      const attachments = Array.isArray(detail.attachments)
        ? (detail.attachments as Record<string, unknown>[]).map((att) => ({
            ...att,
            size: typeof att.size === "number" ? att.size : typeof att.size_bytes === "number" ? att.size_bytes : 0,
          }))
        : [];
      return {
        ...detailRest,
        ...(typeof rawThreadId === "string" && rawThreadId ? { external_thread_id: rawThreadId } : {}),
        uid: args.uid,
        account_id: accountId,
        provider_native_id: String(detail.provider_native_id ?? externalId),
        folder: String(detail.folder ?? ref?.folder ?? parsed?.folder ?? "INBOX"),
        from: Array.isArray(detail.from) ? detail.from : [],
        to: Array.isArray(detail.to) ? detail.to : [],
        text: typeof detail.text === "string" ? detail.text : typeof detail.text_body === "string" ? detail.text_body : "",
        html: typeof detail.html === "string" ? detail.html : typeof detail.html_body === "string" ? detail.html_body : "",
        size: typeof detail.size === "number" ? detail.size : typeof detail.size_bytes === "number" ? detail.size_bytes : 0,
        preview: typeof detail.preview === "string" ? detail.preview : typeof detail.snippet === "string" ? detail.snippet : undefined,
        attachments,
        flags,
        source: PLUGIN_ID,
      };
    },
    20,
  );

  ctx.hooks.addFilter<React.ReactNode[]>(
    "mail.message.actions",
    (actions, rawContext) => {
      const context = (rawContext ?? {}) as {
        folder?: string;
        message?: Record<string, unknown>;
      };
      const folder = context.folder ?? "";
      const message = context.message;
      if (!message) {
        return actions;
      }
      const isExternal =
        folder === "__unified_inbox__" ||
        folder.startsWith("external:") ||
        message.source === PLUGIN_ID ||
        message.linked_account_id != null;
      if (!isExternal) {
        return actions;
      }
      return [
        ...actions,
        <ExternalMailMessageActions
          key="external-mail-actions"
          ctx={ctx}
          folder={folder}
          message={message}
        />,
      ];
    },
    20,
  );

  ctx.regions.register("workspace.settings.tabs", {
    id: "external-mail-accounts",
    priority: 20,
    when: (regionCtx) => !regionCtx?.pluginId || regionCtx.pluginId === PLUGIN_ID,
    render: () => (
      <ExternalMailSettingsPanel
        ctx={ctx}
        onAccountsChanged={(accts) => {
          cachedAccounts = accts;
        }}
      />
    ),
  });

  ctx.regions.register("workspace.app.external-mail", {
    id: "external-mail-app",
    priority: 20,
    render: () => (
      <div className="mx-auto max-w-4xl p-6">
        <ExternalMailSettingsPanel
          ctx={ctx}
          onAccountsChanged={(accts) => {
            cachedAccounts = accts;
            ctx.hooks.doAction("mail.accounts.changed", { source: PLUGIN_ID, accounts: accts });
          }}
        />
      </div>
    ),
  });

  return () => {
    ctx.hooks.removeAll();
    ctx.regions.removeAll();
  };
}

export default activate;
