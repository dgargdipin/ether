import type { ReactNode } from "react";
import { SettingsRow } from "./SettingsRow";
import { t } from "../i18n";
import { builtinMetadataSources, type BuiltinMetadataSource } from "../lib/metadataSources";
import { Field, SecretInput, TestButton, type TestState } from "./fields";

export function MetadataKeyFields({
  source,
  value,
  test,
  disabled,
  readOnly,
  allowEmptyTest,
  rowDescription,
  onChange,
  onTest,
}: {
  source: BuiltinMetadataSource;
  value: string;
  test: TestState;
  disabled?: boolean;
  /** Locks the key input but still allows testing the effective key. */
  readOnly?: boolean;
  allowEmptyTest?: boolean;
  rowDescription?: ReactNode;
  onChange: (value: string) => void;
  onTest: () => void;
}) {
  const provider = builtinMetadataSources[source];
  const label = provider.label();
  const input = (
    <SecretInput
      ariaLabel={label}
      value={value}
      disabled={disabled || readOnly || test.status === "running"}
      onChange={onChange}
    />
  );
  const actions = (
    <div className="flex flex-wrap items-center gap-x-4 gap-y-2">
      <TestButton
        state={test}
        onTest={onTest}
        disabled={disabled || (!allowEmptyTest && !value.trim())}
      />
      <a
        href={provider.keyURL}
        target="_blank"
        rel="noreferrer"
        className="text-sm text-primary underline"
      >
        {t("Get an API key")}
      </a>
    </div>
  );
  if (rowDescription !== undefined) {
    return (
      <SettingsRow
        title={label}
        description={rowDescription}
        control={
          <div className="space-y-2 sm:w-56 lg:w-72">
            {input}
            {actions}
          </div>
        }
      />
    );
  }
  return (
    <div className="space-y-3">
      <Field label={label}>{input}</Field>
      {actions}
    </div>
  );
}
