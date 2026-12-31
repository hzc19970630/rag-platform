import { api, jsonInit } from "./client";

export interface MFAPrincipalFields {
  mfaEnabled?: boolean;
  mfaSetupRequired?: boolean;
}

export interface LoginChallengeResponse {
  token?: string;
  expiresAt?: string;
  mfaRequired?: boolean;
  mfaChallengeToken?: string;
  mfaChallengeExpiresAt?: string;
}

export interface MFAStatusResponse {
  enabled: boolean;
  enrolledAt?: string | null;
  recoveryCodesRemaining: number;
  required: boolean;
}

export interface MFASetupResponse {
  secret: string;
  otpauthUri: string;
  issuer: string;
  accountName: string;
}

export interface MFAConfirmRequest {
  code: string;
}

export interface MFAConfirmResponse {
  enabled: boolean;
  enrolledAt?: string | null;
  recoveryCodes: string[];
  recoveryCodesRemaining: number;
}

export interface MFADisableRequest {
  code: string;
  currentPassword?: string;
}

export interface MFARegenerateRecoveryCodesRequest {
  code: string;
}

export interface MFARegenerateRecoveryCodesResponse {
  recoveryCodes: string[];
  recoveryCodesRemaining: number;
}

export interface MFAVerifyRequest {
  challengeToken?: string;
  code: string;
}

export const mfaQueryKeys = {
  status: ["auth", "mfa", "status"] as const,
};

export function principalMFAState(principal: unknown): { mfaEnabled: boolean; mfaSetupRequired: boolean } {
  const fields = (principal ?? {}) as MFAPrincipalFields;
  return {
    mfaEnabled: Boolean(fields.mfaEnabled),
    mfaSetupRequired: Boolean(fields.mfaSetupRequired),
  };
}

export function getMFAStatus(): Promise<MFAStatusResponse> {
  return api<MFAStatusResponse>("/auth/mfa/status");
}

export function startMFASetup(): Promise<MFASetupResponse> {
  return api<MFASetupResponse>("/auth/mfa/setup", { method: "POST" });
}

export function confirmMFASetup(input: MFAConfirmRequest): Promise<MFAConfirmResponse> {
  return api<MFAConfirmResponse>("/auth/mfa/confirm", jsonInit(input));
}

export function disableMFA(input: MFADisableRequest): Promise<MFAStatusResponse> {
  return api<MFAStatusResponse>("/auth/mfa/disable", jsonInit(input));
}

export function regenerateMFARecoveryCodes(
  input: MFARegenerateRecoveryCodesRequest,
): Promise<MFARegenerateRecoveryCodesResponse> {
  return api<MFARegenerateRecoveryCodesResponse>("/auth/mfa/recovery-codes/regenerate", jsonInit(input));
}

export function verifyMFAChallenge(input: MFAVerifyRequest): Promise<LoginChallengeResponse> {
  return api<LoginChallengeResponse>("/auth/mfa/verify", jsonInit(input));
}
