import { afterEach, describe, expect, it } from "vitest";
import { loadLocale, t } from "../i18n";
import { STATUS_LABEL, problemLine, problemText } from "./problems";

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

  it("reads a problem's status as the adjective, apart from the verb on buttons", async () => {
    expect(STATUS_LABEL.open).toBe("Open");
    await loadLocale("de");
    expect(STATUS_LABEL.open).toBe("Offen");
    expect(t("Open")).toBe("Öffnen");
  });
});
