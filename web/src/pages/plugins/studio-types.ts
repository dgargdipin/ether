export interface StudioDiagnostic {
  file: string;
  line: number;
  column: number;
  text: string;
  severity: "error" | "warning";
}

export interface StudioTemplate {
  id: string;
  label: string;
  summary: string;
  kind: string;
  capabilities: string[];
  defaultPluginId: string;
  defaultName: string;
  defaultRoute: string;
  defaultPage?: string;
  supportsSlot?: boolean;
  files: Record<string, string>;
}

export interface StudioProject {
  id: string;
  template: string;
  name: string;
  pluginId: string;
  slot?: string;
  files: Record<string, string>;
  shadow: boolean;
  settings?: Record<string, unknown>;
  diagnostics: StudioDiagnostic[];
  defaultPage?: string;
  defaultRoute?: string;
  createdAt: string;
  updatedAt: string;
}

export interface StudioProjectSummary {
  id: string;
  template: string;
  name: string;
  pluginId: string;
  slot?: string;
  shadow: boolean;
  errors: number;
  updatedAt: string;
}

export interface StudioCompileResult {
  ok: boolean;
  diagnostics: StudioDiagnostic[];
  jsSize?: number;
  sourcemapSize?: number;
}

export interface StudioCheckItem {
  id: string;
  category: string;
  label: string;
  status: "pass" | "fail" | "warn";
  message?: string;
  fix?: string;
}

export interface StudioCheckReport {
  ok: boolean;
  checks: StudioCheckItem[];
  diagnostics: StudioDiagnostic[];
}

export interface StudioCallRecord {
  id: number;
  plugin: string;
  route: string;
  method: string;
  status: number;
  ms: number;
  error?: string;
  request?: string;
  response?: string;
  created: string;
}

export interface StudioValidationHint {
  callId?: number;
  route: string;
  severity: "warning" | "error" | "info";
  message: string;
  suggestedFix: string;
  field?: string;
}

export interface StudioJournalEntry {
  id: number;
  plugin: string;
  op: string;
  detail: string;
  inverse?: unknown;
  shadow: boolean;
  undone: boolean;
  created: string;
}
