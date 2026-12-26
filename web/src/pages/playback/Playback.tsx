import * as S from "../settings/schema";
import { useMemo } from "react";
import { useNavigate, useParams } from "react-router-dom";
import { useApp } from "../../app-context";
import { ConfigSection } from "../../components/ConfigSection";
import { DomainPage, useRouteTab } from "../../components/layout";
import { PageSections } from "../../components/PageHeader";
import { localized, t } from "../../i18n";
import { useLocale } from "../../i18n/react";
import { DeviceCapabilities } from "./Devices";
import {
  HardwareStatus,
  automaticEncoderLimitText,
  canUseRtxVideo,
  canUseVaapi,
  useHardwareStatus,
  type Hardware,
} from "./Hardware";
import { MarkerCoverage } from "./Markers";
import { SkipButtons } from "./SkipButtons";
import { HouseholdAudio } from "./HouseholdAudio";
import { Prerolls } from "./Prerolls";
import { SubtitleTiming } from "./SubtitleTiming";
import { DiscMenus } from "./DiscMenus";

const TABS = localized(
  () =>
    [
      { key: "audio", label: t("Audio") },
      { key: "subtitles", label: t("Subtitles") },
      { key: "transcoding", label: t("Streams & transcoding") },
      { key: "devices", label: t("App compatibility") },
      { key: "extras", label: t("Extras") },
      { key: "prerolls", label: t("Pre-rolls") },
    ] as const,
);

const SUBTITLE_TRANSLATION = localized(() => [
  {
    title: t("Subtitle translation"),
    fields: [
      {
        key: "translateMissing",
        label: t("Translate missing subtitles with AI"),
        kind: "bool" as const,
        help: t(
          "When playback starts and the usual lookup finds no subtitle in the viewer’s preferred language, translate an existing text track in the background.",
        ),
      },
    ],
  },
]);

const VIDEO_TRANSCODING_OFF_DISABLED = new Set([
  "hwAccel",
  "vaapiDevice",
  "maxTranscodes",
  "pauseReleaseMinutes",
  "rtxVideo",
]);

/**
 * How a chosen release reaches the screen: audio, subtitles, streams and
 * transcoding, what each app can play, and what plays around the title.
 * Forms stay mounted across tabs, so edits on several tabs save together.
 */
export default function Playback() {
  const tab = useRouteTab(TABS);
  const { section } = useParams();
  const navigate = useNavigate();
  // Subtitles splits into how subtitles behave (settings) and the tool that
  // repairs a downloaded file (timing). The settings draft stays mounted on
  // both, so an unsaved change survives a look at the tool.
  const subtitlesPart = tab === "subtitles" && section === "timing" ? "timing" : "settings";
  const prerollsPart = section === "list" ? "list" : "settings";
  const { locale } = useLocale();
  const { boot, dashboard } = useApp();
  const externalCommands = boot.capabilities?.["external-commands"] !== false;
  const videoEncode = boot.capabilities?.["video-encode"] !== false;
  const liveTV = boot.capabilities?.livetv !== false;
  const hw = useHardwareStatus(tab === "transcoding" && videoEncode);
  const hwData = hw.data ?? (dashboard?.sections?.hwaccel as Hardware | undefined) ?? null;
  const showVaapi = canUseVaapi(hwData);
  const showRtx = canUseRtxVideo(hwData);
  const automaticLimitLabel = automaticEncoderLimitText(hwData);
  const transcodeGroups = useMemo(
    () =>
      S.TRANSCODE.filter((g) => g.id !== "enhance" || (videoEncode && showRtx)).map((g) => {
        if (g.id !== "convert") return g;
        if (!videoEncode) {
          return {
            ...g,
            fields: g.fields
              .filter((field) => !VIDEO_TRANSCODING_OFF_DISABLED.has(field.key))
              .map((field) => ({ ...field, help: undefined })),
            more: g.more?.filter((field) => !VIDEO_TRANSCODING_OFF_DISABLED.has(field.key)),
          };
        }
        return {
          ...g,
          more: g.more
            ?.filter((field) => showVaapi || field.key !== "vaapiDevice")
            .map((field) =>
              field.key === "maxTranscodes" && field.kind === "number"
                ? { ...field, automaticLabel: automaticLimitLabel }
                : field,
            ),
        };
      }),
    [automaticLimitLabel, locale, showRtx, showVaapi, videoEncode],
  );
  return (
    <DomainPage title={t("Playback")} base="/playback" tabs={TABS} active={tab}>
      {tab === "transcoding" && videoEncode ? <HardwareStatus state={hw} /> : null}
      <ConfigSection
        hidden={tab !== "transcoding"}
        configKey="server"
        endpoint="server"
        groups={S.STREAM_LIMITS}
        fieldHelp={(field, { config, streamLimit }) => {
          if (field.key !== "maxStreams" || !streamLimit) return field.help;
          const { effective, usenetConnections } = streamLimit;
          const current =
            config.server.maxStreams > 0
              ? t("Current limit for all playback: {count}", { count: effective })
              : effective > 0
                ? t("Current Usenet stream limit: {count} ({connections} connections).", {
                    count: effective,
                    connections: usenetConnections,
                  })
                : t("No automatic limit is in effect.");
          return (
            <>
              {field.help} {current}
            </>
          );
        }}
        label={t("Streams & transcoding")}
      />
      <ConfigSection
        hidden={tab !== "transcoding"}
        configKey="transcode"
        endpoint="transcode"
        groups={transcodeGroups}
        fieldDisabled={(field, draft) =>
          draft.videoTranscoding === "off" && VIDEO_TRANSCODING_OFF_DISABLED.has(field.key)
        }
        onSaved={() => void hw.reload()}
        label={t("Streams & transcoding")}
      />
      <ConfigSection
        hidden={tab !== "transcoding"}
        configKey="resolver"
        groups={S.DEVICE_PLAYBACK}
        label={t("Automatic playback")}
        fieldDisabled={() => !videoEncode}
      />
      {liveTV && (
        <ConfigSection
          hidden={tab !== "transcoding"}
          configKey="liveTV"
          endpoint="livetv"
          groups={S.LIVE_LATENCY}
          label={t("Live TV")}
        />
      )}
      {tab === "transcoding" ? (
        <DiscMenus
          policyLocked={boot.capabilities?.["disc-menus"] === false}
          javaAllowed={boot.capabilities?.["disc-menus.java"] !== false}
        />
      ) : null}
      {tab === "devices" ? <DeviceCapabilities /> : null}
      {tab === "prerolls" ? (
        <PageSections
          ariaLabel={t("Pre-rolls")}
          active={prerollsPart}
          onSelect={(key) =>
            navigate(key === "list" ? "/playback/prerolls/list" : "/playback/prerolls")
          }
          tabs={[
            { key: "settings", label: t("Settings") },
            { key: "list", label: t("Pre-roll list") },
          ]}
        />
      ) : null}
      <ConfigSection
        hidden={tab !== "prerolls" || prerollsPart !== "settings"}
        configKey="extras"
        groups={S.EXTRAS}
        label={t("Trailers")}
        fieldHelp={(field, _response, draft) =>
          field.key === "enabled" &&
          externalCommands &&
          draft.enabled &&
          !String(draft.resolverCommand ?? "").trim()
            ? t(
                "Trailers use yt-dlp. Install yt-dlp, or set your own resolver command under More options.",
              )
            : field.help
        }
      />
      {tab === "prerolls" ? <Prerolls part={prerollsPart} /> : null}
      <SkipButtons hidden={tab !== "extras"} />
      {tab === "extras" ? <MarkerCoverage /> : null}
      <ConfigSection
        hidden={tab !== "extras"}
        configKey="personalize"
        groups={[...S.UP_NEXT, ...S.TITLE_DETAILS]}
        label={t("Extras")}
      />
      {tab === "subtitles" ? (
        <PageSections
          ariaLabel={t("Subtitles sections")}
          active={subtitlesPart}
          onSelect={(key) =>
            navigate(key === "timing" ? "/playback/subtitles/timing" : "/playback/subtitles")
          }
          tabs={[
            { key: "settings", label: t("Settings") },
            { key: "timing", label: t("Timing fixes") },
          ]}
        />
      ) : null}
      {tab === "audio" || tab === "subtitles" ? (
        <HouseholdAudio part={tab} hidden={tab === "subtitles" && subtitlesPart === "timing"} />
      ) : null}
      <ConfigSection
        hidden={tab !== "subtitles" || subtitlesPart !== "settings"}
        configKey="subtitles"
        groups={SUBTITLE_TRANSLATION}
        label={t("Subtitle translation")}
      />
      {tab === "subtitles" && subtitlesPart === "timing" ? <SubtitleTiming /> : null}
    </DomainPage>
  );
}
