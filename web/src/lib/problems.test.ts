import { afterEach, describe, expect, it } from "vitest";
import { loadLocale, t } from "../i18n";
import { STATUS_LABEL, problemLine, problemText, timelineText } from "./problems";

afterEach(() => loadLocale("en"));

describe("problem copy", () => {
  it("renders from the key in the active language and falls back to the English", async () => {
    const key = "problems.playback.never_started.headline";
    expect(problemText(key, { name: "Den TV", count: 1 }, "x")).toBe(
      "Den TV couldn't start 1 title",
    );
    await loadLocale("de");
    expect(problemText(key, { name: "Den TV", count: 3 }, "x")).toBe(
      "Den TV konnte 3 Titel nicht starten",
    );
    expect(problemText("problems.not_a_key", {}, "As sent")).toBe("As sent");
    expect(problemLine({ label: "As sent" })).toBe("As sent");
  });

  it("translates the database warning's next step and settings link", async () => {
    await loadLocale("de");
    const key = "problems.system.database_reader_held";
    expect(problemText(`${key}.summary`, {}, "As sent")).toContain(
      "Falls die Datenbank in einer anderen App geöffnet ist, schließen Sie sie dort.",
    );
    expect(problemLine({ labelKey: `${key}.done.paused`, label: "As sent" })).toBe(
      "Hintergrundaktualisierungen pausiert, solange die Datenbank belegt ist",
    );
    expect(problemLine({ labelKey: `${key}.fix.settings`, label: "As sent" })).toBe(
      "Datenbankeinstellungen öffnen",
    );
  });

  it("translates both the forced-stop summary and the advice for its installation", async () => {
    await loadLocale("de");
    const key = "problems.server.forced_stop.summary";
    const summary = "Ether sollte beendet werden und wurde gestoppt, bevor es fertig war.";
    expect(problemText(key, {}, "As sent")).toBe(summary);
    expect(
      problemText(key, { adviceKey: "problems.server.forced_stop.advice_windows" }, "As sent"),
    ).toBe(
      `${summary} Beende Ether über den Infobereich und warte, bis es geschlossen ist, bevor du Windows neu startest.`,
    );
  });

  it("translates a pause in the timeline, with its title and count", async () => {
    await loadLocale("fr");
    expect(timelineText("Salon paused to buffer during Dune (3 times in a short while)")).toBe(
      "Salon s’est mis en pause pour charger la vidéo pendant Dune ×3",
    );
    expect(timelineText("Salon paused to buffer during a title")).toBe(
      "Salon s’est mis en pause pour charger la vidéo",
    );
    expect(timelineText("Something else happened")).toBe("Something else happened");
  });

  it("reads a problem's status as the adjective, apart from the verb on buttons", async () => {
    expect(STATUS_LABEL.open).toBe("Open");
    await loadLocale("de");
    expect(STATUS_LABEL.open).toBe("Offen");
    expect(t("Open")).toBe("Öffnen");
  });
});
