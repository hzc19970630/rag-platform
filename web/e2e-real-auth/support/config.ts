export type RealAuthConfig = {
  baseURL: string;
  apiBase: string;
  adminAEmail: string;
  adminAInitialPassword: string;
  adminANewPassword: string;
  adminBEmail: string;
  adminBPassword: string;
  adminBNewPassword: string;
};

function envValue(name: string, fallback: string): string {
  const raw = process.env[name];
  if (raw === undefined) return fallback;
  return raw.trim();
}

export function loadRealAuthConfig(): RealAuthConfig {
  const baseURL = envValue("E2E_REAL_AUTH_BASE_URL", "http://127.0.0.1:5174").replace(/\/$/, "");
  const adminBPassword = envValue("E2E_ADMIN_B_PASSWORD", "E2eAdminB_Init#2026!");
  const defaultAdminBNew =
    adminBPassword === "E2eAdminB_Rot#2026!"
      ? "E2eAdminB_Rot2#2026!"
      : "E2eAdminB_Rot#2026!";

  return {
    baseURL,
    apiBase: `${baseURL}/api/v1`,
    adminAEmail: envValue("E2E_ADMIN_A_EMAIL", "admin-a@e2e.test"),
    adminAInitialPassword: envValue("E2E_ADMIN_A_INITIAL_PASSWORD", "E2eAdminA_Init#2026!"),
    adminANewPassword: envValue("E2E_ADMIN_A_NEW_PASSWORD", "E2eAdminA_Rot#2026!"),
    adminBEmail: envValue("E2E_ADMIN_B_EMAIL", "admin-b@e2e.test"),
    adminBPassword,
    adminBNewPassword: envValue("E2E_ADMIN_B_NEW_PASSWORD", defaultAdminBNew),
  };
}

export function validateRealAuthConfig(cfg: RealAuthConfig): void {
  const required: Array<[string, string]> = [
    ["E2E_REAL_AUTH_BASE_URL", cfg.baseURL],
    ["E2E_ADMIN_A_EMAIL", cfg.adminAEmail],
    ["E2E_ADMIN_A_INITIAL_PASSWORD", cfg.adminAInitialPassword],
    ["E2E_ADMIN_A_NEW_PASSWORD", cfg.adminANewPassword],
    ["E2E_ADMIN_B_EMAIL", cfg.adminBEmail],
    ["E2E_ADMIN_B_PASSWORD", cfg.adminBPassword],
    ["E2E_ADMIN_B_NEW_PASSWORD", cfg.adminBNewPassword],
  ];
  for (const [name, value] of required) {
    if (!value) {
      throw new Error(`Real-auth E2E configuration error: ${name} must not be empty.`);
    }
  }
  if (cfg.adminAInitialPassword === cfg.adminANewPassword) {
    throw new Error("Real-auth E2E configuration error: E2E_ADMIN_A_NEW_PASSWORD must differ from E2E_ADMIN_A_INITIAL_PASSWORD.");
  }
  if (cfg.adminBPassword === cfg.adminBNewPassword) {
    throw new Error("Real-auth E2E configuration error: E2E_ADMIN_B_NEW_PASSWORD must differ from E2E_ADMIN_B_PASSWORD.");
  }
}
