import { Alert, AlertDescription, AlertTitle, toast } from "@braedonsaunders/appkit-ui";
import { useEffect } from "react";
import { Link, useLocation } from "react-router-dom";
import { useAppOptional } from "../app-context";
import { t } from "../i18n";
import { ApiError, CONFIG_SAVE_FAILURE } from "../lib/api";
import { configFieldMessage, configFieldTarget } from "../lib/config-fields";
import { settingsIndex } from "../lib/settings-index";
import type { FieldError } from "../lib/types";

const inlineErrors = new WeakMap<ApiError, FieldError[]>();

export function useInlineConfigError(error: unknown, fields: FieldError[] | undefined) {
  useEffect(() => {
    if (fields?.length && error instanceof ApiError) inlineErrors.set(error, fields);
  }, [error, fields]);
}

export function ConfigFieldList({
  fields,
  onFollow,
}: {
  fields: FieldError[];
  onFollow?: () => void;
}) {
  const index = settingsIndex();
  return (
    <ul className="mt-1 list-disc space-y-1 break-words ps-5">
      {fields.map((problem, i) => {
        const { href, label } = configFieldTarget(problem.field, index, problem.item);
        return (
          <li key={`${problem.field}-${i}`} title={problem.field}>
            {href ? (
              <Link
                className="font-medium underline underline-offset-2"
                to={href}
                onClick={onFollow}
              >
                {label}
              </Link>
            ) : (
              <strong>{label}</strong>
            )}
            {" — "}
            {configFieldMessage(problem)}
          </li>
        );
      })}
    </ul>
  );
}

/** Save surfaces can retain their local field errors and draft handling. */
export function ConfigSaveFeedback() {
  useEffect(() => {
    const pending = new Set<number>();
    const report = (event: Event) => {
      const error = (event as CustomEvent<ApiError>).detail;
      const fields = error.fields;
      if (!fields?.length) return;
      // Give the save surface time to show any fields it handles inline.
      const timer = window.setTimeout(() => {
        pending.delete(timer);
        const inline = inlineErrors.get(error);
        const remaining = fields.filter((field) => !inline?.includes(field));
        if (!remaining.length) return;
        const id = toast.error(t("Please fix the highlighted fields"), {
          description: (
            <ConfigFieldList
              fields={remaining}
              onFollow={() => {
                toast.dismiss(id);
              }}
            />
          ),
          duration: 12000,
        });
      }, 200);
      pending.add(timer);
    };
    window.addEventListener(CONFIG_SAVE_FAILURE, report);
    return () => {
      window.removeEventListener(CONFIG_SAVE_FAILURE, report);
      pending.forEach((timer) => window.clearTimeout(timer));
    };
  }, []);
  return null;
}

export function SavedConfigWarnings() {
  const { pathname } = useLocation();
  const warnings = useAppOptional()?.dashboard?.configWarnings;
  if (!warnings?.length) return null;
  const index = settingsIndex();
  const fields = warnings.filter(({ field }) => {
    const { page } = configFieldTarget(field, index);
    return page === pathname || (pathname === "/sources" && page === "/sources/debrid");
  });
  if (!fields.length) return null;
  return (
    <Alert className="border-warning/40 bg-warning-subtle">
      <AlertTitle>{t("Saved settings need attention")}</AlertTitle>
      <AlertDescription>
        <ConfigFieldList fields={fields} />
      </AlertDescription>
    </Alert>
  );
}
