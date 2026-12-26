import {
  Badge,
  Button,
  SearchSelect,
  SettingsSection,
  Spinner,
  toast,
} from "@braedonsaunders/appkit-ui";
import { RefreshCw, X } from "lucide-react";
import { useCallback, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { Link } from "react-router-dom";
import { Artwork } from "../../components/Artwork";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { NumberInput, PasswordInput } from "../../components/fields";
import { Section } from "../../components/layout";
import { TitleSearch } from "../../components/pickers";
import { titleSubtitle } from "../../components/Poster";
import { SaveBar, useDraft } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { localized, t, tn } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import { apiFetch, errorMessage } from "../../lib/api";
import type { TitleCard } from "../../lib/contract";
import { useAsync, useMediaQuery } from "../../lib/hooks";
import type { MetadataEndpointOverride } from "../../lib/metadataSources";
import { MetadataWorkspace } from "./MetadataWorkspace";

export type RatingSettings = {
  enabled: boolean;
  provider: string;
  apiKey: string;
  backupProvider: string;
  backupApiKey: string;
  critic: string;
  audience: string;
  missing: string;
  cacheHours: number;
};
type RatingBadge = { source: string; value: number; scale: number };

/** The server keeps the key and sends this placeholder back. */
const STORED_KEY = "[configured]";

const SCORE_CHOICES = localized(() => [
  { value: "", label: t("Keep catalogue default") },
  { value: "imdb", label: "IMDb" },
  { value: "tomatoes", label: t("Rotten Tomatoes critics") },
  { value: "popcorn", label: t("Rotten Tomatoes audience (MDBList)") },
]);

const RATINGS_SELECT_TRIGGER_CLASS =
  "h-auto min-h-10 py-2 [&>span]:overflow-visible [&>span]:whitespace-normal [&>span]:break-words [&>span]:text-clip";

/**
 * Field-level draft. A saved document adopts only fields the user has not
 * changed, so a card toggle can update `enabled` without wiping an unsaved
 * cache interval. `adopt` takes a server response wholesale after our own save.
 */
function useFieldDraft<T extends Record<string, unknown>>(saved: T | null) {
  const savedKey = useMemo(() => JSON.stringify(saved ?? null), [saved]);
  const [adopted, setAdopted] = useState(savedKey);
  const [base, setBase] = useState(savedKey);
  const [draft, setDraft] = useState<T | null>(() => (saved ? structuredClone(saved) : null));
  if (adopted !== savedKey) {
    let next: T | null;
    if (!saved) next = null;
    else if (!draft || base === "null" || JSON.stringify(draft) === base)
      next = structuredClone(saved);
    else {
      const previous = JSON.parse(base) as T;
      next = { ...draft };
      for (const key of Object.keys(saved) as (keyof T)[]) {
        if (JSON.stringify(draft[key]) === JSON.stringify(previous[key])) next[key] = saved[key];
      }
    }
    setAdopted(savedKey);
    setBase(savedKey);
    setDraft(next);
  }
  const dirty = draft !== null && JSON.stringify(draft) !== savedKey;
  const reset = useCallback(() => {
    setDraft(saved ? structuredClone(saved) : null);
    setBase(savedKey);
    // savedKey stands in for the saved snapshot.
  }, [savedKey]);
  const adopt = useCallback((next: T) => {
    const key = JSON.stringify(next);
    setAdopted(key);
    setBase(key);
    setDraft(structuredClone(next));
  }, []);
  return { draft, setDraft, dirty, reset, adopt };
}

/** OMDb / MDBList rating sources, edited in place, with a live badge check beside them. */
export function RatingSources({
  saved,
  onPersisted,
  persist,
  disabled,
  accountOnIntegrations,
  keysOnly,
  mdblistEndpoint,
  setup = false,
}: {
  /** Parent-owned saved document. Omit on the metadata page, which loads its own. */
  saved?: RatingSettings | null;
  /** Called with the server's saved document after this form's own successful save. */
  onPersisted?: (next: RatingSettings) => void;
  /** Serialize this save with other integration writes. */
  persist?: (task: () => Promise<void>) => Promise<unknown>;
  /** Disable the shared save bar while another integration write is in flight. */
  disabled?: boolean;
  /** Metadata keeps the score choices. The API key is edited on Integrations. */
  accountOnIntegrations?: boolean;
  /** Integrations: only the provider account (provider and API key). */
  keysOnly?: boolean;
  /** Environment base URL override for MDBList, when active. */
  mdblistEndpoint?: MetadataEndpointOverride;
  setup?: boolean;
} = {}) {
  const compact = useMediaQuery("(max-width: 767px)");
  const controlled = saved !== undefined;
  const doc = useAsync(() => apiFetch<RatingSettings>("/discovery/ratings/settings"), []);
  const external = useFieldDraft(controlled ? (saved ?? null) : null);
  const internal = useDraft(controlled ? undefined : doc.data);
  const draft = controlled ? external.draft : internal.draft;
  const setDraft = controlled ? external.setDraft : internal.setDraft;
  const dirty = controlled ? external.dirty : internal.dirty;
  const reset = controlled ? external.reset : internal.reset;
  const draftRef = useRef(draft);
  draftRef.current = draft;
  const providerDraftKeys = useRef<Record<string, string>>({});
  const [saving, setSaving] = useState(false);
  const [savedRevision, setSavedRevision] = useState(0);
  const [error, setError] = useState<unknown>(null);

  // The metadata page shares its workspace with Posters and Episode order.
  // A bare spinner here unmounts that chrome and the tab switch flickers.
  const hold = (node: ReactNode) =>
    accountOnIntegrations ? (
      <MetadataWorkspace
        fullWidth
        aside={null}
        main={<div className="mx-auto w-full max-w-(--breakpoint-2xl) p-4 sm:p-6">{node}</div>}
      />
    ) : (
      node
    );
  if (!controlled && doc.error)
    return hold(<ErrorPanel error={doc.error} onRetry={() => void doc.reload()} />);
  if (controlled && saved == null && doc.error)
    return hold(<ErrorPanel error={doc.error} onRetry={() => void doc.reload()} />);
  if (!draft) return hold(<Spinner size={20} label={t("Loading rating settings")} />);

  const set = (patch: Partial<RatingSettings>) => setDraft({ ...draft, ...patch });
  const save = async () => {
    const write = async () => {
      const body = draftRef.current;
      if (!body) return;
      setSaving(true);
      setError(null);
      try {
        // The integration owns the provider, keys and on/off switch. Keep the
        // saved connection when changing how scores are shown in Metadata.
        const latest = accountOnIntegrations
          ? await apiFetch<RatingSettings>("/discovery/ratings/settings")
          : body;
        const payload = setup
          ? { ...body, enabled: true }
          : accountOnIntegrations
            ? {
                ...latest,
                critic: body.critic,
                audience: body.audience,
                missing: body.missing,
                cacheHours: body.cacheHours,
              }
            : body;
        const next = await apiFetch<RatingSettings>("/discovery/ratings/settings", {
          method: "PUT",
          body: JSON.stringify(payload),
        });
        providerDraftKeys.current = {};
        if (controlled) {
          external.adopt(next);
          onPersisted?.(next);
        } else {
          doc.setData(next);
        }
        setSavedRevision((revision) => revision + 1);
        toast.success(t("Rating sources saved"));
      } catch (e) {
        setError(e);
      } finally {
        setSaving(false);
      }
    };
    if (persist) await persist(write);
    else await write();
  };

  const saveBar = (
    <SaveBar
      dirty={dirty}
      saving={saving}
      disabled={disabled}
      error={error}
      onSave={save}
      onDiscard={() => {
        reset();
        providerDraftKeys.current = {};
        setError(null);
      }}
    />
  );
  // Keep explicit replacements and clears when a provider temporarily leaves
  // the draft. Discard and a successful save end this draft's lifetime.
  const rememberKeys = () => {
    providerDraftKeys.current[draft.provider] = draft.apiKey;
    if (draft.backupProvider) providerDraftKeys.current[draft.backupProvider] = draft.backupApiKey;
  };
  const draftKeyFor = (provider: string) => {
    if (Object.hasOwn(providerDraftKeys.current, provider))
      return providerDraftKeys.current[provider];
    const current = controlled ? saved : doc.data;
    if (provider === current?.provider) return current.apiKey;
    if (provider && provider === current?.backupProvider) return current.backupApiKey;
    return "";
  };
  const providerRow = (
    <SettingsRow
      setting="ratings-provider"
      title={<label htmlFor="ratings-provider">{t("Provider")}</label>}
      description={t(
        "OMDb has IMDb, Rotten Tomatoes critics and Metacritic. MDBList adds audience and Letterboxd scores.",
      )}
      control={
        <div className="sm:w-72">
          <SearchSelect
            {...searchSelectLabels()}
            id="ratings-provider"
            ariaLabel={t("Provider")}
            value={draft.provider}
            options={[
              { value: "omdb", label: "OMDb" },
              { value: "mdblist", label: "MDBList" },
            ]}
            onChange={(provider) => {
              if (provider === draft.provider) return;
              rememberKeys();
              if (provider === draft.backupProvider) {
                set({
                  provider,
                  apiKey: draft.backupApiKey,
                  backupProvider: draft.provider,
                  backupApiKey: draft.apiKey,
                });
              } else {
                set({ provider, apiKey: draftKeyFor(provider) });
              }
            }}
          />
        </div>
      }
    />
  );
  const keyRow = (
    <SettingsRow
      setting="ratings-api-key"
      stacked
      title={<label htmlFor="ratings-key">{t("API key")}</label>}
      description={
        draft.apiKey === STORED_KEY
          ? t("Saved. Leave as is to keep it, or type a new key to replace it.")
          : t("Your own key from the provider's website.")
      }
      control={
        <PasswordInput
          id="ratings-key"
          autoComplete="new-password"
          spellCheck={false}
          className="sm:w-64"
          value={draft.apiKey}
          onFocus={(e) => {
            if (draft.apiKey === STORED_KEY) e.currentTarget.select();
          }}
          onChange={(e) => set({ apiKey: e.currentTarget.value })}
        />
      }
    />
  );
  if (keysOnly)
    return (
      <>
        {setup && error ? <MutationError error={error} /> : null}
        <SettingsSection>
          {mdblistEndpoint ? (
            <p className="[overflow-wrap:anywhere] px-5 pt-3 text-xs text-fg-muted">
              {t("MDBList uses a custom endpoint ({variable}): {url}", {
                variable: mdblistEndpoint.variable,
                url: mdblistEndpoint.url,
              })}
            </p>
          ) : null}
          {providerRow}
          {keyRow}
          <SettingsRow
            setting="ratings-backup-provider"
            title={<label htmlFor="ratings-backup">{t("Backup ratings provider")}</label>}
            control={
              <div className="sm:w-72">
                <SearchSelect
                  {...searchSelectLabels()}
                  id="ratings-backup"
                  ariaLabel={t("Backup ratings provider")}
                  value={draft.backupProvider || ""}
                  options={[
                    { value: "", label: t("None") },
                    ...(draft.provider !== "omdb" ? [{ value: "omdb", label: "OMDb" }] : []),
                    ...(draft.provider !== "mdblist"
                      ? [{ value: "mdblist", label: "MDBList" }]
                      : []),
                  ]}
                  onChange={(backupProvider) => {
                    if (backupProvider !== draft.backupProvider) {
                      rememberKeys();
                      set({ backupProvider, backupApiKey: draftKeyFor(backupProvider) });
                    }
                  }}
                />
              </div>
            }
          />
          {draft.backupProvider && (
            <SettingsRow
              setting="ratings-backup-api-key"
              stacked
              title={<label htmlFor="ratings-backup-key">{t("Backup API key")}</label>}
              control={
                <PasswordInput
                  id="ratings-backup-key"
                  autoComplete="new-password"
                  value={draft.backupApiKey || ""}
                  onChange={(e) => set({ backupApiKey: e.currentTarget.value })}
                />
              }
            />
          )}
        </SettingsSection>
        {setup ? (
          <form
            id="ratings-integration-setup"
            onSubmit={(event) => {
              event.preventDefault();
              if (!saving && !disabled) void save();
            }}
          />
        ) : (
          saveBar
        )}
      </>
    );

  const availableScores: [string, string, string][] = [
    ["IMDb", t("Yes"), t("Yes")],
    [t("Rotten Tomatoes critics"), t("Yes"), t("Yes")],
    [t("Rotten Tomatoes audience"), "—", t("Yes")],
    ["Metacritic", t("Yes"), t("Yes")],
    ["Letterboxd", "—", t("Yes")],
  ];
  const persistedRatings = controlled ? saved : doc.data;
  const ratingsConnected = Boolean(persistedRatings?.enabled);
  const missingOptions = [
    { value: "tmdb", label: t("Use catalogue rating") },
    { value: "none", label: t("Show no rating") },
  ];
  const missingValue = draft.missing || "tmdb";
  const missingSelectedLabel = missingOptions.find((o) => o.value === missingValue)?.label;

  return (
    <>
      <MetadataWorkspace
        fullWidth
        aside={null}
        main={
          <div className="mx-auto w-full max-w-(--breakpoint-2xl) space-y-6 p-4 sm:p-6">
            {accountOnIntegrations && !ratingsConnected ? (
              <p className="text-sm text-fg-muted">
                {t("External rating providers are off.")}{" "}
                <Link to="/services" className="font-medium text-primary hover:underline">
                  {t("Connect OMDb or MDBList in Integrations")}
                </Link>
              </p>
            ) : null}
            <SettingsSection
              title={t("Rating sources")}
              description={t(
                "Show IMDb and Rotten Tomatoes scores. Missing scores stay blank. The provider's US content rating (such as TV-G) also rates titles TMDB leaves unrated.",
              )}
            >
              {(
                [
                  ["critic", t("Plex rating"), t("The main score on a title's page.")],
                  ["audience", t("Plex audience rating"), t("The second score beside it.")],
                ] as const
              ).map(([key, label, hint]) => {
                const options = [
                  ...(key === "audience" ? [{ value: "none", label: t("None") }] : []),
                  ...SCORE_CHOICES,
                ];
                const selectedLabel = options.find((o) => o.value === draft[key])?.label;
                return (
                  <SettingsRow
                    key={key}
                    setting={
                      key === "critic" ? "ratings-plex-rating" : "ratings-plex-audience-rating"
                    }
                    title={<label htmlFor={`ratings-${key}`}>{label}</label>}
                    description={hint}
                    control={
                      <div className="w-full sm:w-[22rem]" title={selectedLabel}>
                        <SearchSelect
                          id={`ratings-${key}`}
                          ariaLabel={label}
                          value={draft[key]}
                          options={options}
                          triggerClassName={RATINGS_SELECT_TRIGGER_CLASS}
                          onChange={(value) => set({ [key]: value })}
                          {...searchSelectLabels()}
                        />
                      </div>
                    }
                  />
                );
              })}
              <SettingsRow
                setting="ratings-when-missing"
                title={<label htmlFor="ratings-missing">{t("When a rating is missing")}</label>}
                control={
                  <div className="w-full sm:w-[22rem]" title={missingSelectedLabel}>
                    <SearchSelect
                      id="ratings-missing"
                      ariaLabel={t("When a rating is missing")}
                      value={missingValue}
                      options={missingOptions}
                      triggerClassName={RATINGS_SELECT_TRIGGER_CLASS}
                      onChange={(missing) => set({ missing })}
                      {...searchSelectLabels()}
                    />
                  </div>
                }
              />
              <SettingsRow
                setting="ratings-keep-scores-for"
                title={<label htmlFor="ratings-cache">{t("Keep scores for")}</label>}
                description={t("Hours before a title's scores are looked up again.")}
                control={
                  <span className="flex w-full items-center gap-2 sm:w-[22rem]">
                    <NumberInput
                      id="ratings-cache"
                      className="w-24"
                      min={1}
                      max={2160}
                      value={draft.cacheHours}
                      onChange={(n) => set({ cacheHours: n })}
                    />
                    <span className="text-sm text-fg-muted">
                      {tn(draft.cacheHours, "hour", "hours")}
                    </span>
                  </span>
                }
              />
            </SettingsSection>
            <BadgePreview
              enabled={ratingsConnected}
              dirty={dirty}
              sourcesKey={JSON.stringify([savedRevision, persistedRatings])}
            />
            <Section title={t("Available scores")}>
              {compact ? (
                <ul className="divide-y divide-border rounded-lg border border-border bg-surface">
                  {availableScores.map(([score, omdb, mdblist]) => (
                    <li key={score} className="space-y-1.5 p-3 text-sm">
                      <p className="font-medium text-fg">{score}</p>
                      <dl className="grid grid-cols-2 gap-2 text-xs">
                        <div>
                          <dt className="text-fg-subtle">OMDb</dt>
                          <dd className="text-fg">{omdb}</dd>
                        </div>
                        <div>
                          <dt className="text-fg-subtle">MDBList</dt>
                          <dd className="text-fg">{mdblist}</dd>
                        </div>
                      </dl>
                    </li>
                  ))}
                </ul>
              ) : (
                <div className="overflow-x-auto">
                  <table className="metadata-table">
                    <thead>
                      <tr>
                        <th>{t("Score")}</th>
                        <th>OMDb</th>
                        <th>MDBList</th>
                      </tr>
                    </thead>
                    <tbody>
                      {availableScores.map((row) => (
                        <tr key={row[0]}>
                          {row.map((cell, i) => (
                            <td key={i}>{cell}</td>
                          ))}
                        </tr>
                      ))}
                    </tbody>
                  </table>
                </div>
              )}
            </Section>
          </div>
        }
      />

      {saveBar}
    </>
  );
}

/** Look up one title's badges with the saved sources. */
function BadgePreview({
  enabled,
  dirty,
  sourcesKey,
}: {
  enabled: boolean;
  dirty: boolean;
  sourcesKey: string;
}) {
  const [title, setTitle] = useState<TitleCard | null>(null);
  const [badges, setBadges] = useState<RatingBadge[] | null>(null);
  const [busy, setBusy] = useState(false);
  const generation = useRef(0);
  useLayoutEffect(() => {
    setBadges(null);
    setBusy(false);
    return () => {
      generation.current++;
    };
  }, [sourcesKey]);

  const refresh = async (card: TitleCard) => {
    const request = ++generation.current;
    setBusy(true);
    try {
      const result = await apiFetch<RatingBadge[]>(`/discovery/ratings/refresh/${card.key}`, {
        method: "POST",
        body: "{}",
      });
      if (request === generation.current) setBadges(result);
    } catch (e) {
      if (request === generation.current) {
        toast.error(t("Couldn't look up ratings"), { description: errorMessage(e) });
      }
    } finally {
      if (request === generation.current) setBusy(false);
    }
  };
  return (
    <Section
      title={t("Title badges")}
      description={
        enabled
          ? t("Check the scores Plex will show for a title.")
          : t("Turn on external ratings and save to check a title's scores.")
      }
    >
      {title ? (
        <div className="space-y-3">
          <div className="flex items-center gap-3">
            <Artwork src={title.poster} alt="" title="" className="h-16 w-11 shrink-0 rounded" />
            <div className="min-w-0 flex-1">
              <p className="truncate text-sm font-medium text-fg">{title.title}</p>
              <p className="truncate text-xs text-fg-muted">{titleSubtitle(title)}</p>
            </div>
            <Button
              variant="ghost"
              size="icon"
              className="size-8"
              aria-label={t("Choose another title")}
              onClick={() => {
                generation.current++;
                setTitle(null);
                setBadges(null);
                setBusy(false);
              }}
            >
              <X size={14} />
            </Button>
          </div>
          <Button
            variant="outline"
            size="sm"
            disabled={busy || !enabled}
            onClick={() => void refresh(title)}
          >
            <RefreshCw size={14} /> {busy ? t("Looking up…") : t("Refresh ratings")}
          </Button>
          {dirty ? (
            <p className="text-xs text-fg-muted">
              {t("Uses your saved sources, not unsaved changes.")}
            </p>
          ) : null}
          {badges ? (
            badges.length ? (
              <ul className="flex flex-wrap gap-1.5" aria-label={t("Rating badges")}>
                {badges.map((b) => (
                  <li key={b.source}>
                    <Badge variant="outline">
                      {b.source}: {b.value}/{b.scale}
                    </Badge>
                  </li>
                ))}
              </ul>
            ) : (
              <p className="text-sm text-fg-muted">{t("No scores found for this title.")}</p>
            )
          ) : null}
        </div>
      ) : (
        <TitleSearch placeholder={t("Find a movie or show…")} onPick={setTitle} />
      )}
    </Section>
  );
}
