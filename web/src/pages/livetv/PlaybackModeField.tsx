import { SearchSelect } from "@braedonsaunders/appkit-ui";
import { useId } from "react";
import { Field } from "../../components/fields";
import { t } from "../../i18n";
import { searchSelectLabels } from "../../i18n/appkit-labels";
import type { PlaybackMode } from "./model";

type Props =
  | { value: PlaybackMode; inherited?: never; onChange: (mode: PlaybackMode) => void }
  | {
      value: PlaybackMode | "";
      inherited: PlaybackMode;
      onChange: (mode: PlaybackMode | "") => void;
    };

export function PlaybackModeField(props: Props) {
  const id = useId();
  const label = t("Playback mode");
  const automatic = t("Automatic");
  const copyFirst = t("Copy-first");
  const options = [
    { value: "automatic", label: automatic },
    { value: "copy-first", label: copyFirst },
  ];
  if (props.inherited !== undefined) {
    options.unshift({
      value: "",
      label: t("Use source setting ({mode})", {
        mode: props.inherited === "copy-first" ? copyFirst : automatic,
      }),
    });
  }
  return (
    <Field
      label={label}
      htmlFor={id}
      hint={
        <>
          {t(
            "Copy-first uses less processing and shares one connection per channel. An unreliable stream may pause or cut out.",
          )}{" "}
          {t("Forced conversion, channel looks, and Rock solid take priority.")}
        </>
      }
    >
      <SearchSelect
        id={id}
        ariaLabel={label}
        value={props.value}
        options={options}
        searchable={false}
        onChange={(value) => {
          if (value === "automatic" || value === "copy-first") props.onChange(value);
          else if (value === "" && props.inherited !== undefined) props.onChange(value);
        }}
        {...searchSelectLabels()}
      />
    </Field>
  );
}
