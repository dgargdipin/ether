import { SettingsSection } from "@braedonsaunders/appkit-ui";
import type { ReactNode } from "react";
import { t } from "../../i18n";
import type { MetadataEndpointOverride } from "../../lib/metadataSources";

/**
 * MDBList has no app credentials: each viewer pastes their own API key from
 * their Sign-in & devices tab. The on/off switch is the Integrations overview card.
 */
export function MDBListSettings({
  footer,
  customEndpoint,
}: {
  footer?: ReactNode;
  customEndpoint?: MetadataEndpointOverride;
}) {
  return (
    <SettingsSection
      title={undefined}
      description={t(
        "Each viewer pastes their own MDBList API key from their Sign-in & devices tab (MDBList Preferences → API).",
      )}
      footer={footer ?? undefined}
    >
      {customEndpoint ? (
        <p className="[overflow-wrap:anywhere] px-5 py-3 text-xs text-fg-muted">
          {t("Using custom endpoint ({variable}): {url}", {
            variable: customEndpoint.variable,
            url: customEndpoint.url,
          })}
        </p>
      ) : null}
    </SettingsSection>
  );
}
