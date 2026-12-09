// @vitest-environment jsdom
//
// The roles hooks refresh what may be stale when a request is refused: the
// role, grant, member or endpoint may already be gone. Mocks the HTTP action
// hooks to capture the options each roles hook passes, then drives onError.
import { createElement, type ReactNode } from "react"
import { cleanup, renderHook } from "@testing-library/react"
import { QueryClient, QueryClientProvider } from "@tanstack/react-query"
import { afterEach, describe, expect, it, vi } from "vitest"
import "@/lib/i18n"
import { queryKeys } from "@/lib/api/keys"
import {
  useCreateRole,
  useDeleteRole,
  useGrantRole,
  useRevokeGrant,
  useUpdateRole,
} from "./use-roles"

type Options = { onError?: (err: unknown) => void }

const captured = vi.hoisted(() => ({
  options: undefined as Options | undefined,
}))

vi.mock("@/lib/api/action", () => {
  const capture = ({ options }: { options?: Options }) => {
    captured.options = options
    return {}
  }
  return {
    useHTTPActionPost: capture,
    useHTTPActionPatch: capture,
    useHTTPActionDelete: capture,
  }
})

vi.mock("@/lib/api/error", () => ({ handleHttpError: vi.fn() }))

afterEach(cleanup)

function refusedKeys(useHook: () => unknown) {
  const client = new QueryClient()
  const invalidate = vi.spyOn(client, "invalidateQueries")
  const wrapper = ({ children }: { children: ReactNode }) =>
    createElement(QueryClientProvider, { client }, children)
  renderHook(useHook, { wrapper })
  captured.options?.onError?.(new Error("refused"))
  return invalidate.mock.calls.map(([filters]) => filters?.queryKey)
}

describe("roles hooks on a refusal", () => {
  it.each([
    ["create", () => useCreateRole("org-1")],
    ["edit", () => useUpdateRole("org-1", "role-1")],
    ["grant", () => useGrantRole("org-1", "role-1")],
    ["delete", () => useDeleteRole("org-1")],
    ["revoke", () => useRevokeGrant("org-1")],
  ])("%s refetches the roles, members and webhooks", (_, useHook) => {
    expect(refusedKeys(useHook)).toEqual(
      expect.arrayContaining([
        queryKeys.organizations.roles("org-1"),
        queryKeys.organizations.members("org-1"),
        queryKeys.organizations.webhooks("org-1"),
      ])
    )
  })
})
