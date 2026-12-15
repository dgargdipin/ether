import { SettingsSection, Spinner, Switch } from "@braedonsaunders/appkit-ui";
import { ErrorPanel } from "../../components/feedback";
import { t } from "../../i18n";
import { SaveBar } from "../../components/SaveBar";
import { SettingsRow } from "../../components/SettingsRow";
import { useDiscoverySettings } from "../viewers/sections/WatchlistDefaults";

/**
 * Features that use the owner's language model or speech-to-text, edited in
 * place under Settings › Integrations › Language model.
 */
export function LanguageFeatures({
  textModelReady = false,
  speechReady = false,
}: {
  textModelReady?: boolean;
  speechReady?: boolean;
}) {
  const s = useDiscoverySettings();
  if (s.doc.error) return <ErrorPanel error={s.doc.error} onRetry={() => void s.doc.reload()} />;
  if (!s.draft)
    return (
      <div className="py-6 text-center">
        <Spinner size={18} label={t("Loading language features")} />
      </div>
    );
  const draft = s.draft;
  const set = (patch: Partial<typeof draft>) => s.setDraft({ ...draft, ...patch });
  return (
    <>
      <SettingsSection title={t("Language features")}>
        <FeatureRow
          id="llm-natural-search"
          title={t("Natural-language search")}
          does={t("Viewers can search with a sentence, such as “90s heist movies”.")}
          checked={draft.naturalSearch}
          onChange={(on) => set({ naturalSearch: on })}
          ready={textModelReady}
          setupLabel={t("Needs a language model")}
        />
        <FeatureRow
          id="llm-recaps"
          title={t("Recaps")}
          does={t(
            "Viewers get a short previously-on summary of episodes they have already finished.",
          )}
          checked={draft.recaps}
          onChange={(on) => set({ recaps: on })}
          ready={textModelReady}
          setupLabel={t("Needs a language model")}
        />
        <FeatureRow
          id="llm-subtitle-translate"
          title={t("Translate subtitles")}
          does={t("Turns a subtitle track the title already has into another language.")}
          checked={Boolean(draft.subtitleTranslate)}
          onChange={(on) => set({ subtitleTranslate: on })}
          ready={textModelReady}
          setupLabel={t("Needs a language model")}
        />
        <FeatureRow
          id="llm-speech"
          title={t("Subtitles from the audio")}
          does={t("Writes timed subtitles by listening to the audio.")}
          checked={Boolean(draft.speechToText)}
          onChange={(on) => set({ speechToText: on })}
          ready={speechReady}
          setupLabel={t("Needs speech-to-text")}
        />
        <FeatureRow
          id="llm-overview"
          title={t("Translate descriptions")}
          does={t("Translates the overview and tagline into the viewer's language.")}
          checked={Boolean(draft.overviewTranslate)}
          onChange={(on) => set({ overviewTranslate: on })}
          ready={textModelReady}
          setupLabel={t("Needs a language model")}
        />
      </SettingsSection>
      <SaveBar
        dirty={s.dirty}
        saving={s.saving}
        error={s.error}
        onSave={() => s.save(t("Language features saved"))}
        onDiscard={s.discard}
      />
    </>
  );
}

function FeatureRow({
  id,
  title,
  does,
  checked,
  onChange,
  ready,
  setupLabel,
}: {
  id: string;
  title: string;
  does: string;
  checked: boolean;
  onChange: (on: boolean) => void;
  ready: boolean;
  setupLabel: string;
}) {
  return (
    <SettingsRow
      setting={id}
      title={<label htmlFor={id}>{title}</label>}
      description={
        <span className="block space-y-1">
          <span className="block">{does}</span>
          {!ready && <span className="block text-warning">{setupLabel}</span>}
        </span>
      }
      control={
        <Switch
          id={id}
          aria-label={title}
          checked={checked}
          onChange={(e) => onChange(e.currentTarget.checked)}
        />
      }
    />
  );
}
