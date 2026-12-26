import { Button, Input, Spinner, Switch } from "@braedonsaunders/appkit-ui";
import { useLayoutEffect, useRef, useState } from "react";
import { Artwork } from "../../components/Artwork";
import { Drawer } from "../../components/Drawer";
import { ErrorPanel, MutationError } from "../../components/feedback";
import { viewerName } from "../../components/pickers";
import { RatingLimitRow } from "../../components/UserLimits";
import { t } from "../../i18n";
import { api, apiFetch } from "../../lib/api";
import type { TitleCard, Viewer } from "../../lib/contract";
import { canonicalRating, RATING_LEVELS } from "../../lib/contentRatings";
import { useAsync } from "../../lib/hooks";
import { equalValue } from "./draftChanges";
import { librariesApi } from "../libraries/api";
import { KID_PRESETS, ListText, normalizePolicy, type SafetyPolicy } from "../viewers/shared";

type Limits = { rating: string; policy: SafetyPolicy };
type Preset = (typeof KID_PRESETS)[number]["value"] | "saved";
type LibraryRowChoice = { keys: string[]; onlyFixed: boolean };

function difference(first: string[], second: string[]) {
  const known = new Set(second.map((value) => value.trim().toLocaleLowerCase()));
  return first.filter((value) => !known.has(value.trim().toLocaleLowerCase()));
}

function union(first: string[], second: string[]) {
  return [...first, ...difference(second, first)];
}

function blockedListChanges(before: string[], after: string[]) {
  return {
    kept: before.filter((value) => difference([value], after).length === 0),
    added: difference(after, before),
    removed: difference(before, after),
  };
}

function BlockedListReview({
  before,
  after,
  label,
}: {
  before: string[];
  after: string[];
  label: string;
}) {
  const { kept, added, removed } = blockedListChanges(before, after);
  return (
    <div>
      <dt className="font-medium">{label}</dt>
      {kept.length ? <dd>{t("Keeps: {items}", { items: kept.join(", ") })}</dd> : null}
      {added.length ? <dd>{t("Adds: {items}", { items: added.join(", ") })}</dd> : null}
      {removed.length ? (
        <dd className="text-warning">{t("Removes: {items}", { items: removed.join(", ") })}</dd>
      ) : null}
      {!after.length && !removed.length ? <dd>{t("None")}</dd> : null}
    </div>
  );
}

function bedtimeLabel(bedtime: SafetyPolicy["bedtime"]) {
  return bedtime ? t("{start} to {end}", { start: bedtime.time, end: bedtime.wakeTime }) : t("Off");
}

type ChosenRow = { id: string; title: string; poster?: string };
type HomeRowChoice = ChosenRow & {
  chosen: boolean;
  family: boolean;
  suggestible: boolean;
  items: TitleCard[];
};

function fitsChildRating(item: TitleCard, rating: string) {
  if (!rating) return true;
  const index = (value: string) =>
    RATING_LEVELS.findIndex(({ value: standard }) => standard === canonicalRating(value));
  const level = index(item.contentRating ?? "");
  return level >= 0 && level <= index(rating);
}

function ChosenRows({ rows }: { rows: ChosenRow[] }) {
  if (!rows.length) return <p className="text-fg-muted">{t("No rows selected")}</p>;
  return (
    <ul className="space-y-1.5">
      {rows.map((row) => (
        <li key={row.id} className="flex items-center gap-2 rounded-lg bg-bg-subtle p-1.5">
          {row.poster ? (
            <Artwork src={row.poster} alt="" className="h-11 w-8 shrink-0 rounded object-cover" />
          ) : null}
          <span>{row.title}</span>
        </li>
      ))}
    </ul>
  );
}

export function ChildSetup({
  viewer,
  homeRows,
  currentOnlyFixed,
  onClose,
  onSavePage,
  onComplete,
}: {
  viewer: Viewer;
  homeRows: HomeRowChoice[];
  currentOnlyFixed: boolean;
  onClose: () => void;
  onComplete: () => void;
  onSavePage: (
    rating: string,
    onlyFixed: boolean,
    selectedRows: string[],
    libraryRows: LibraryRowChoice | undefined,
    recordSave: () => void,
  ) => Promise<void>;
}) {
  const setup = useAsync(
    async (signal) => {
      const [users, libraries, pages, policy] = await Promise.all([
        api.users(),
        librariesApi.list(signal),
        api.pages(),
        apiFetch<Partial<SafetyPolicy>>(`/safety/policies/${viewer.id}`, { signal }),
      ]);
      const user = users.find((entry) => entry.id === viewer.id);
      if (!user || user.isOwner) throw new Error(t("This viewer’s limits aren’t available."));
      return {
        libraries,
        pages,
        allowed: user.allowedLibraries ?? [],
        current: { rating: user.maxContentRating ?? "", policy: normalizePolicy(policy) },
      };
    },
    [viewer.id],
  );
  const [preset, setPreset] = useState<Preset>("saved");
  const [editedRating, setEditedRating] = useState<string>();
  const [policyEdits, setPolicyEdits] = useState<
    Pick<Partial<SafetyPolicy>, "bedtime" | "blockedGenres" | "blockedKeywords">
  >({});
  const defaults = useAsync(
    async (signal) => {
      const age = preset === "saved" ? "family" : preset;
      const { maxContentRating, ...policy } = await apiFetch<
        Partial<SafetyPolicy> & { maxContentRating: string }
      >(`/safety/policies/presets/kids?age=${age}`, { signal });
      return { age, rating: maxContentRating, policy: normalizePolicy(policy) };
    },
    [preset],
  );
  const suggestion =
    defaults.data?.age === (preset === "saved" ? "family" : preset) ? defaults.data : undefined;
  const current = setup.data?.current;
  const limits: Limits | undefined = current
    ? {
        rating:
          editedRating ??
          (preset === "saved" ? current.rating : (suggestion?.rating ?? current.rating)),
        policy: { ...current.policy, ...policyEdits },
      }
    : undefined;
  const rating = limits?.rating;
  const bedtime = limits?.policy.bedtime;
  const bedtimeTimes = bedtime ??
    suggestion?.policy.bedtime ?? { time: "20:00", wakeTime: "06:00", timezone: "" };
  const [bedtimeDraft, setBedtimeDraft] = useState<NonNullable<SafetyPolicy["bedtime"]>>();
  const times = bedtimeDraft ?? bedtimeTimes;
  const eligibility = useAsync(
    async (signal) => {
      if (rating === undefined) return;
      return { rating, choices: await librariesApi.childChoices(rating, signal) };
    },
    [rating],
  );
  const choices = eligibility.data?.rating === rating ? eligibility.data?.choices : undefined;
  const [decisions, setDecisions] = useState<Record<number, boolean>>({});
  const [step, setStep] = useState(0);
  const [onlyFixed, setOnlyFixed] = useState(currentOnlyFixed);
  const [rowChoices, setRowChoices] = useState<Record<string, boolean>>({});
  const suggested = (row: HomeRowChoice) =>
    !currentOnlyFixed &&
    Boolean(rating) &&
    row.suggestible &&
    row.items.some(
      (item) =>
        fitsChildRating(item, rating ?? "") &&
        (row.family || item.genres?.some((genre) => /^(family|animation)$/i.test(genre))),
    );
  const chosenRows = homeRows.filter((row) => rowChoices[row.id] ?? (row.chosen || suggested(row)));
  const [libraryOnlyFixed, setLibraryOnlyFixed] = useState<boolean>();
  const [saving, setSaving] = useState(false);
  const inFlight = useRef(false);
  const savedChanges = useRef(false);
  const savedUser = useRef(false);
  const [saveError, setSaveError] = useState<{ error: unknown; partial: boolean }>();
  const closeRef = useRef(onClose);
  useLayoutEffect(() => {
    closeRef.current = onClose;
  }, [onClose]);
  useLayoutEffect(() => {
    // The screen picker can still be animating out when this drawer opens.
    const previousOverlays = new Set(document.querySelectorAll("[data-ui-overlay]"));
    const onEscape = (event: KeyboardEvent) => {
      if (event.key !== "Escape" || event.defaultPrevented) return;
      if (
        [...document.querySelectorAll("[data-ui-overlay]")].some((el) => !previousOverlays.has(el))
      )
        return;
      event.preventDefault();
      event.stopPropagation();
      if (!inFlight.current) closeRef.current();
    };
    window.addEventListener("keydown", onEscape, true);
    return () => window.removeEventListener("keydown", onEscape, true);
  }, []);
  const [accessSaved, setAccessSaved] = useState(false);
  const selected =
    setup.data?.libraries.filter(
      (library) =>
        decisions[library.id] ??
        (setup.data?.allowed.length
          ? setup.data.allowed.includes(library.id)
          : choices?.[library.id] === "fits" && !library.hidden),
    ) ?? [];
  const allLibraries = Boolean(setup.data && selected.length === setup.data.libraries.length);
  const libraryPages =
    setup.data?.pages.filter(
      (page) => page.catalogue && selected.some((library) => library.id === page.library),
    ) ?? [];
  const patchPolicy = (policy: typeof policyEdits) =>
    setPolicyEdits((edits) => ({ ...edits, ...policy }));
  const selectedIds = selected.map(({ id }) => id);
  const previousIds = setup.data?.allowed.length
    ? setup.data.allowed
    : (setup.data?.libraries.map(({ id }) => id) ?? []);
  const libraryChanges =
    setup.data?.libraries.filter(
      (library) => selectedIds.includes(library.id) !== previousIds.includes(library.id),
    ) ?? [];
  const libraryKeys = libraryPages.map(({ key }) => key);
  const libraryKey = libraryKeys.join(",");
  const pageSettings = useAsync(
    async () => ({
      key: libraryKey,
      pages: step >= 2 ? await Promise.all(libraryKeys.map((key) => api.page(key))) : [],
    }),
    [step, libraryKey],
  );
  const savedLibraryModes =
    pageSettings.data?.key === libraryKey
      ? pageSettings.data.pages.map(
          ({ page }) =>
            page.variants?.find((variant) => variant.viewer === viewer.id)?.onlyFixed ??
            page.onlyFixed ??
            false,
        )
      : [];
  const savedLibraryChoice =
    savedLibraryModes.length === libraryPages.length &&
    savedLibraryModes.every((mode) => mode === savedLibraryModes[0])
      ? savedLibraryModes[0]
      : undefined;
  const activeLibraryChoice = libraryOnlyFixed ?? savedLibraryChoice;
  const ready = Boolean(limits && (preset === "saved" || suggestion));
  const steps = [
    t("Content rating limit"),
    t("Libraries this viewer can open"),
    t("Home rows"),
    t("Check what they’ll see"),
  ];
  const save = async () => {
    if (inFlight.current || !limits || !setup.data || !selected.length || !choices) return;
    inFlight.current = true;
    setSaving(true);
    setSaveError(undefined);
    const recordSave = () => {
      savedChanges.current = true;
    };
    try {
      if (!accessSaved && current) {
        const userChanges = {
          ...(limits.rating !== current.rating ? { maxContentRating: limits.rating } : {}),
          ...(libraryChanges.length ? { allowedLibraries: allLibraries ? [] : selectedIds } : {}),
        };
        if (!savedUser.current && Object.keys(userChanges).length) {
          await api.updateUser(viewer.id, userChanges);
          savedUser.current = true;
          recordSave();
        }
        if (!equalValue(limits.policy, current.policy)) {
          const url = `/safety/policies/${viewer.id}`;
          const latest = normalizePolicy(await apiFetch<Partial<SafetyPolicy>>(url));
          const next = { ...latest };
          // Apply explicit edits relative to the reviewed values, preserving newer limits.
          for (const field of ["blockedGenres", "blockedKeywords"] as const) {
            const { added, removed } = blockedListChanges(
              current.policy[field],
              limits.policy[field],
            );
            next[field] = union(difference(latest[field], removed), added);
          }
          if (!equalValue(current.policy.bedtime, limits.policy.bedtime))
            next.bedtime = limits.policy.bedtime ?? null;
          if (!equalValue(latest, next)) {
            await apiFetch(url, { method: "PUT", body: JSON.stringify(next) });
            recordSave();
          }
        }
        setAccessSaved(true);
      }
      await onSavePage(
        limits.rating,
        onlyFixed,
        chosenRows.map(({ id }) => id),
        libraryOnlyFixed === undefined
          ? undefined
          : { keys: libraryKeys, onlyFixed: libraryOnlyFixed },
        recordSave,
      );
      onComplete();
    } catch (error) {
      setSaveError({ error, partial: savedChanges.current });
    } finally {
      inFlight.current = false;
      setSaving(false);
    }
  };
  return (
    <Drawer
      open
      onClose={() => {
        if (!saving) onClose();
      }}
      title={t("Set up {viewer} as a child", { viewer: viewerName(viewer) })}
      size="md"
      footer={
        <div className="w-full space-y-3">
          {saveError ? (
            <MutationError
              error={saveError.error}
              title={
                saveError.partial
                  ? t("Some child settings were saved. Try again to finish setup.")
                  : t("Couldn’t finish setup. You can try again.")
              }
            />
          ) : null}
          <div className="flex flex-wrap justify-end gap-2">
            <Button variant="ghost" disabled={saving} onClick={onClose}>
              {t("Cancel")}
            </Button>
            {step > 0 ? (
              <Button
                variant="outline"
                disabled={saving || accessSaved || saveError?.partial}
                onClick={() => {
                  setSaveError(undefined);
                  setStep(step - 1);
                }}
              >
                {t("Back")}
              </Button>
            ) : null}
            {step < steps.length - 1 ? (
              <Button
                disabled={
                  !setup.data ||
                  !ready ||
                  Boolean(bedtime && (!times.time || !times.wakeTime)) ||
                  (step === 1 && (!choices || !selected.length))
                }
                onClick={() => setStep(step + 1)}
              >
                {t("Next")}
              </Button>
            ) : (
              <Button disabled={saving || !selected.length} onClick={() => void save()}>
                {saving ? t("Saving…") : saveError ? t("Try again") : t("Save")}
              </Button>
            )}
          </div>
        </div>
      }
    >
      {setup.error ? (
        <ErrorPanel error={setup.error} onRetry={() => void setup.reload()} />
      ) : !setup.data ? (
        <Spinner size={20} label={t("Loading…")} />
      ) : (
        <div className="space-y-5">
          {!saveError && !saving ? (
            <p className="text-sm text-warning">{t("Suggested, not applied yet")}</p>
          ) : null}
          <h3 className="text-lg font-semibold">
            {step + 1} / {steps.length} · {steps[step]}
          </h3>
          {step === 0 ? (
            <div className="space-y-4">
              <fieldset className="flex flex-wrap gap-2">
                <legend className="mb-2 text-sm text-fg-muted">
                  {t("Choose a starting point, then review the settings below.")}
                </legend>
                {[{ value: "saved" as const, label: t("Current settings") }, ...KID_PRESETS].map(
                  (option) => (
                    <label
                      key={option.value}
                      className="flex items-center gap-2 rounded-lg border border-border p-2 text-sm max-md:min-h-10"
                    >
                      <Input
                        type="radio"
                        name="child-preset"
                        className="size-4"
                        checked={preset === option.value}
                        onChange={() => {
                          setEditedRating(undefined);
                          setPreset(option.value);
                        }}
                      />
                      {option.label}
                    </label>
                  ),
                )}
              </fieldset>
              {defaults.error && !ready ? (
                <ErrorPanel error={defaults.error} onRetry={() => void defaults.reload()} />
              ) : !limits || !ready ? (
                <Spinner size={18} label={t("Loading…")} />
              ) : (
                <div className="space-y-3 rounded-xl border border-border p-3">
                  <RatingLimitRow value={limits.rating} onChange={setEditedRating} />
                  <label className="flex items-center gap-2 text-sm font-medium max-md:min-h-10">
                    <Switch
                      checked={Boolean(bedtime)}
                      onChange={(event) => {
                        if (!event.currentTarget.checked) setBedtimeDraft(times);
                        patchPolicy({ bedtime: event.currentTarget.checked ? times : null });
                      }}
                    />
                    {t("Bedtime")}
                  </label>
                  <div className="flex flex-wrap gap-3">
                    {(
                      [
                        ["time", t("Bedtime starts")],
                        ["wakeTime", t("Wake time")],
                      ] as const
                    ).map(([field, label]) => (
                      <label key={field} className="space-y-1 text-sm">
                        <span className="block">{label}</span>
                        <Input
                          type="time"
                          value={times[field]}
                          onChange={(event) => {
                            const next = { ...times, [field]: event.currentTarget.value };
                            setBedtimeDraft(next);
                            if (bedtime) patchPolicy({ bedtime: next });
                          }}
                        />
                      </label>
                    ))}
                  </div>
                  {preset !== "saved" && suggestion ? (
                    <label className="flex items-start gap-2 text-sm max-md:min-h-10">
                      <Input
                        type="checkbox"
                        className="mt-0.5 size-4"
                        checked={
                          difference(
                            suggestion.policy.blockedKeywords,
                            limits.policy.blockedKeywords,
                          ).length === 0 &&
                          difference(suggestion.policy.blockedGenres, limits.policy.blockedGenres)
                            .length === 0
                        }
                        onChange={(event) => {
                          const merge = event.currentTarget.checked
                            ? union
                            : (values: string[], suggested: string[]) =>
                                difference(values, suggested);
                          patchPolicy({
                            blockedGenres: merge(
                              limits.policy.blockedGenres,
                              difference(
                                suggestion.policy.blockedGenres,
                                current?.policy.blockedGenres ?? [],
                              ),
                            ),
                            blockedKeywords: merge(
                              limits.policy.blockedKeywords,
                              difference(
                                suggestion.policy.blockedKeywords,
                                current?.policy.blockedKeywords ?? [],
                              ),
                            ),
                          });
                        }}
                      />
                      <span>
                        {t("Add the preset’s blocked terms")}
                        <span className="block text-fg-muted">
                          {[
                            ...suggestion.policy.blockedGenres,
                            ...suggestion.policy.blockedKeywords,
                          ].join(", ")}
                        </span>
                      </span>
                    </label>
                  ) : null}
                  <div className="space-y-1 text-sm">
                    <p>{t("Blocked keywords")}</p>
                    <ListText
                      ariaLabel={t("Blocked keywords")}
                      value={limits.policy.blockedKeywords}
                      onChange={(blockedKeywords) => patchPolicy({ blockedKeywords })}
                    />
                  </div>
                  <div className="space-y-1 text-sm">
                    <p>{t("Blocked genres")}</p>
                    <ListText
                      ariaLabel={t("Blocked genres")}
                      value={limits.policy.blockedGenres}
                      onChange={(blockedGenres) => patchPolicy({ blockedGenres })}
                    />
                  </div>
                </div>
              )}
            </div>
          ) : null}
          {step === 1 ? (
            eligibility.error && !choices ? (
              <ErrorPanel error={eligibility.error} onRetry={() => void eligibility.reload()} />
            ) : !choices ? (
              <Spinner size={18} label={t("Checking library ratings")} />
            ) : (
              <fieldset className="space-y-2">
                <p className="text-sm text-fg-muted">
                  {t("Check the libraries this viewer should be allowed to open.")}
                </p>
                {setup.data.libraries.map((library) => (
                  <label
                    key={library.id}
                    className="flex items-start gap-2 rounded-lg border border-border p-2 text-sm max-md:min-h-10"
                  >
                    <Input
                      type="checkbox"
                      className="mt-0.5 size-4 shrink-0"
                      checked={selected.some(({ id }) => id === library.id)}
                      onChange={(event) =>
                        setDecisions({ ...decisions, [library.id]: event.currentTarget.checked })
                      }
                    />
                    <span>
                      {library.name}
                      {choices[library.id] === "above" ? (
                        <span className="block text-warning">
                          {rating
                            ? t("This library has titles the {rating} limit will hide", { rating })
                            : t("No titles available")}
                        </span>
                      ) : choices[library.id] === "unknown" ? (
                        <span className="block text-warning">
                          {t("Couldn’t check title ratings")}
                        </span>
                      ) : null}
                    </span>
                  </label>
                ))}
                {!selected.length ? (
                  <p className="text-sm text-warning">
                    {t("Choose at least one library to keep open.")}
                  </p>
                ) : allLibraries ? (
                  <p className="rounded-lg bg-warning-subtle p-3 text-sm text-warning">
                    {t("Can still open every library")}
                  </p>
                ) : null}
              </fieldset>
            )
          ) : null}
          {step === 2 ? (
            <div className="space-y-4 text-sm">
              <label className="flex items-center gap-3 max-md:min-h-10">
                <Switch
                  checked={onlyFixed}
                  onChange={(event) => setOnlyFixed(event.currentTarget.checked)}
                />
                {t("Only rows I choose")}
              </label>
              {onlyFixed ? (
                <fieldset className="space-y-2">
                  <legend className="mb-2 text-fg-muted">
                    {t("Their Home will only show the rows you tick.")}
                  </legend>
                  {homeRows.map((row) => (
                    <label
                      key={row.id}
                      className="flex items-start gap-2 rounded-lg border border-border p-2 max-md:min-h-10"
                    >
                      <Input
                        type="checkbox"
                        className="mt-0.5 size-4 shrink-0"
                        checked={chosenRows.some(({ id }) => id === row.id)}
                        onChange={(event) =>
                          setRowChoices({ ...rowChoices, [row.id]: event.currentTarget.checked })
                        }
                      />
                      <span>
                        {row.title}
                        {suggested(row) && !row.chosen ? (
                          <span className="ms-2 text-fg-muted">{t("Suggested")}</span>
                        ) : null}
                      </span>
                    </label>
                  ))}
                  {!chosenRows.length ? (
                    <p className="text-warning">
                      {t("With no rows ticked, their Home will be empty.")}
                    </p>
                  ) : null}
                </fieldset>
              ) : null}
              {libraryPages.length ? (
                <div>
                  <h4 className="mb-1 font-medium">{t("Library pages")}</h4>
                  <div>
                    <fieldset className="space-y-2">
                      <legend className="mb-1 text-fg-muted">
                        {libraryPages.map((page) => page.name).join(", ")}
                      </legend>
                      <label className="flex items-start gap-2 rounded-lg border border-border p-2 max-md:min-h-10">
                        <Input
                          type="radio"
                          name="library-rows"
                          className="mt-0.5 size-4 shrink-0"
                          checked={activeLibraryChoice === false}
                          disabled={saving}
                          onChange={() => setLibraryOnlyFixed(false)}
                        />
                        <span>
                          {rating
                            ? t("Same row suggestions as everyone ({rating} and below only)", {
                                rating,
                              })
                            : t("Same row suggestions as everyone")}
                        </span>
                      </label>
                      <label className="flex items-start gap-2 rounded-lg border border-border p-2 max-md:min-h-10">
                        <Input
                          type="radio"
                          name="library-rows"
                          className="mt-0.5 size-4 shrink-0"
                          checked={activeLibraryChoice === true}
                          disabled={saving}
                          onChange={() => setLibraryOnlyFixed(true)}
                        />
                        <span>
                          {t("Only rows you choose")}
                          <span className="block text-fg-muted">
                            {t("Rows you picked for everyone can still appear here.")}
                          </span>
                        </span>
                      </label>
                      {activeLibraryChoice === undefined &&
                      savedLibraryModes.length === libraryPages.length ? (
                        <p className="text-fg-muted">
                          {t(
                            "Your library pages have different settings. Choose an option to use it on all these pages.",
                          )}
                        </p>
                      ) : null}
                    </fieldset>
                  </div>
                </div>
              ) : null}
            </div>
          ) : null}
          {step === 3 && limits && current ? (
            <dl className="space-y-3 rounded-xl border border-border p-4 text-sm">
              <div>
                <dt className="font-medium">
                  {t("{viewer} can open", { viewer: viewerName(viewer) })}
                </dt>
                <dd>{selected.map((library) => library.name).join(", ")}</dd>
                {libraryChanges.map((library) => (
                  <dd key={library.id}>
                    {selectedIds.includes(library.id)
                      ? t("Adds access to {library}", { library: library.name })
                      : t("Removes access to {library}", { library: library.name })}
                  </dd>
                ))}
                {allLibraries ? (
                  <dd className="text-warning">{t("Can still open every library")}</dd>
                ) : null}
              </div>
              <div>
                <dt className="font-medium">{t("Content rating limit")}</dt>
                <dd className={rating ? "" : "text-warning"}>
                  {rating
                    ? t("Every page, search and library only shows {rating} and below.", { rating })
                    : t("No rating limit")}
                </dd>
                {current.rating !== rating ? (
                  <dd>
                    {t("Changes from {before} to {after}", {
                      before: current.rating || t("No rating limit"),
                      after: rating || t("No rating limit"),
                    })}
                  </dd>
                ) : null}
              </div>
              <div>
                <dt className="font-medium">{t("Bedtime")}</dt>
                <dd>{bedtimeLabel(limits.policy.bedtime)}</dd>
                {!equalValue(current.policy.bedtime, limits.policy.bedtime) ? (
                  <dd>
                    {t("Changes from {before} to {after}", {
                      before: bedtimeLabel(current.policy.bedtime),
                      after: bedtimeLabel(limits.policy.bedtime),
                    })}
                  </dd>
                ) : null}
              </div>
              <BlockedListReview
                before={current.policy.blockedGenres}
                after={limits.policy.blockedGenres}
                label={t("Blocked genres")}
              />
              <BlockedListReview
                before={current.policy.blockedKeywords}
                after={limits.policy.blockedKeywords}
                label={t("Blocked keywords")}
              />
              <div>
                <dt className="mb-1 font-medium">{t("Home")}</dt>
                <dd>
                  {onlyFixed ? t("Only rows I choose") : t("Let Ether add rows")}
                  {onlyFixed ? <ChosenRows rows={chosenRows} /> : null}
                  {onlyFixed !== currentOnlyFixed ? (
                    <p>
                      {t("Changes from {before} to {after}", {
                        before: currentOnlyFixed
                          ? t("Only rows I choose")
                          : t("Let Ether add rows"),
                        after: onlyFixed ? t("Only rows I choose") : t("Let Ether add rows"),
                      })}
                    </p>
                  ) : null}
                </dd>
              </div>
              {libraryPages.length ? (
                <div>
                  <dt className="mb-1 font-medium">{t("Library pages")}</dt>
                  <dd>{libraryPages.map((page) => page.name).join(", ")}</dd>
                  {activeLibraryChoice !== undefined ? (
                    <dd>
                      {activeLibraryChoice
                        ? t("Only rows you choose")
                        : rating
                          ? t("Same row suggestions as everyone ({rating} and below only)", {
                              rating,
                            })
                          : t("Same row suggestions as everyone")}
                    </dd>
                  ) : null}
                </div>
              ) : null}
            </dl>
          ) : null}
        </div>
      )}
    </Drawer>
  );
}
