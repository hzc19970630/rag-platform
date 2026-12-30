import {
  useMutation,
  useQueryClient,
  type QueryKey,
  type UseMutationOptions,
  type UseMutationResult,
} from "@tanstack/react-query";
import { App } from "antd";
import { formatErrorMessage } from "./errorMessages";

export type InvalidateKeys<TData, TVariables> =
  | readonly QueryKey[]
  | ((data: TData, variables: TVariables) => readonly QueryKey[]);

export type MessageResolver<TArg, TVariables> =
  | string
  | ((arg: TArg, variables: TVariables) => string | null | undefined);

export type UseApiMutationOptions<TData = unknown, TVariables = void, TError = unknown> = Omit<
  UseMutationOptions<TData, TError, TVariables>,
  "mutationFn" | "onSuccess" | "onError"
> & {
  mutationFn: (variables: TVariables) => Promise<TData>;
  invalidateKeys?: InvalidateKeys<TData, TVariables>;
  successMessage?: MessageResolver<TData, TVariables>;
  errorMessage?: MessageResolver<TError, TVariables> | false;
  onSuccess?: (data: TData, variables: TVariables) => void | Promise<void>;
  onError?: (error: TError, variables: TVariables) => void | Promise<void>;
};

export function useApiMutation<TData = unknown, TVariables = void, TError = unknown>(
  options: UseApiMutationOptions<TData, TVariables, TError>,
): UseMutationResult<TData, TError, TVariables> {
  const queryClient = useQueryClient();
  const { message } = App.useApp();
  const {
    mutationFn,
    invalidateKeys,
    successMessage,
    errorMessage,
    onSuccess,
    onError,
    ...rest
  } = options;

  return useMutation<TData, TError, TVariables>({
    ...rest,
    mutationFn,
    onSuccess: async (data, variables) => {
      const resolvedSuccess = typeof successMessage === "function"
        ? successMessage(data, variables)
        : successMessage;
      if (resolvedSuccess) {
        message.success(resolvedSuccess);
      }
      if (onSuccess) {
        await onSuccess(data, variables);
      }
      const keys = typeof invalidateKeys === "function"
        ? invalidateKeys(data, variables)
        : invalidateKeys;
      if (keys && keys.length > 0) {
        await Promise.all(
          keys.map((queryKey) => queryClient.invalidateQueries({ queryKey })),
        );
      }
    },
    onError: async (error, variables) => {
      if (errorMessage !== false) {
        const resolvedError = typeof errorMessage === "function"
          ? errorMessage(error, variables)
          : formatErrorMessage(error, errorMessage);
        if (resolvedError) {
          message.error(resolvedError);
        }
      }
      if (onError) {
        await onError(error, variables);
      }
    },
  });
}
