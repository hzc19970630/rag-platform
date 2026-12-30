import { describe, expect, it } from "vitest";
import { ApiError } from "./client";
import { formatErrorMessage, friendlyApiMessage } from "./errorMessages";

describe("friendlyApiMessage", () => {
  it("prefers a known validation message over the generic code", () => {
    expect(friendlyApiMessage("invalid_request", "name is required")).toBe("名称不能为空。");
  });

  it("maps stable error codes to user-facing copy", () => {
    expect(friendlyApiMessage("quota_exceeded", "quota exceeded")).toBe("已达到配额上限，请联系管理员。");
  });

  it("never leaks an unknown backend message", () => {
    expect(friendlyApiMessage("weird_code", "boom: internal detail")).toBe("操作失败，请稍后重试。");
  });
});

describe("formatErrorMessage", () => {
  it("uses ApiError and Error messages when present", () => {
    expect(formatErrorMessage(new ApiError(403, "没有权限", "forbidden"), "fallback")).toBe("没有权限");
    expect(formatErrorMessage(new Error("network offline"), "fallback")).toBe("network offline");
  });

  it("falls back cleanly for empty or non-Error causes", () => {
    expect(formatErrorMessage(new Error(""), "自定义失败提示")).toBe("自定义失败提示");
    expect(formatErrorMessage(null, "自定义失败提示")).toBe("自定义失败提示");
    expect(formatErrorMessage("  direct text  ", "fallback")).toBe("direct text");
    expect(formatErrorMessage(undefined)).toBe("操作失败，请稍后重试。");
  });
});