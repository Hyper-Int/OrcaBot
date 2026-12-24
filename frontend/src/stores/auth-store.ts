// Copyright 2026 Rob Macrae. All rights reserved.
// SPDX-License-Identifier: LicenseRef-Proprietary
// REVISION: auth-store-v2-unicode-header-names

"use client";

import { create } from "zustand";
import { persist } from "zustand/middleware";
import type { User, SubscriptionInfo } from "@/types";
import { generateId } from "@/lib/utils";
import { encodeHeaderValue } from "@/lib/header-value";
import { getCachedSurfaceToken, clearCloudCredential } from "@/lib/tauri-bridge";
import { useDesktopAccountStore } from "@/stores/desktop-account-store";

const MODULE_REVISION = "auth-store-v2-unicode-header-names";
console.log(`[auth-store] REVISION: ${MODULE_REVISION} loaded at ${new Date().toISOString()}`);

/** On desktop, the control plane only honors dev-auth for requests carrying the
 *  per-boot surface token, so include it when present (blocks VM-origin spoofing). */
function surfaceHeader(): Record<string, string> {
  const t = getCachedSurfaceToken();
  return t ? { "X-Orcabot-Surface": t } : {};
}

interface AuthState {
  user: User | null;
  isAuthenticated: boolean;
  isAdmin: boolean;
  isLoading: boolean;
  isAuthResolved: boolean;
  subscription: SubscriptionInfo | null;
}

interface AuthActions {
  /**
   * Login with dev mode (bypasses OAuth)
   */
  loginDevMode: (name: string, email: string) => void;

  /**
   * Logout the current user
   */
  logout: () => void;

  /**
   * Set loading state
   */
  setLoading: (loading: boolean) => void;

  /**
   * Set authenticated user (OAuth bootstrap)
   */
  setUser: (user: User | null, isAdmin?: boolean, subscription?: SubscriptionInfo | null) => void;

  /**
   * Mark auth resolution status
   */
  setAuthResolved: (resolved: boolean) => void;
}

type AuthStore = AuthState & AuthActions;

/**
 * Generate a stable user ID from email
 */
function generateUserId(email: string): string {
  // Create a simple hash from email for consistent ID
  let hash = 0;
  for (let i = 0; i < email.length; i++) {
    const char = email.charCodeAt(i);
    hash = (hash << 5) - hash + char;
    hash = hash & hash;
  }
  return `dev-${Math.abs(hash).toString(36)}`;
}

export const useAuthStore = create<AuthStore>()(
  persist(
    (set) => ({
      // Initial state
      user: null,
      isAuthenticated: false,
      isAdmin: false,
      isLoading: false,
      isAuthResolved: false,
      subscription: null,

      // Actions
      loginDevMode: (name: string, email: string) => {
        const user: User = {
          id: generateUserId(email),
          name: name.trim(),
          email: email.trim().toLowerCase(),
          createdAt: new Date().toISOString(),
        };

        set({
          user,
          isAuthenticated: true,
          isLoading: false,
          isAuthResolved: true,
        });
      },

      logout: () => {
        set({
          user: null,
          isAuthenticated: false,
          isAdmin: false,
          isLoading: false,
          isAuthResolved: true,
          subscription: null,
        });
        // Desktop: also clear the first-run account choice so logout returns to the
        // welcome screen (Free / Google / token) instead of the auto-login
        // re-signing the user straight back in. Centralized here so every logout
        // path (dashboards header, PaywallDialog, …) behaves the same. No-op on web.
        try {
          useDesktopAccountStore.getState().reset();
          // Fully disconnect the cloud account: forget the stored PAT (and revoke it
          // server-side if it was desktop-minted) so a later sign-in re-establishes
          // it cleanly. If the credential file couldn't be removed it may sign the
          // user back in on restart — surface that as a user-visible error (not just
          // a console log). No-op on web.
          clearCloudCredential().catch((e) => {
            console.error("[auth] failed to clear cloud credential on logout:", e);
            void import("sonner").then(({ toast }) => {
              toast.error(
                "Signed out, but the stored cloud credential couldn't be removed from this device. Restart the app and sign out again to fully disconnect."
              );
            });
          });
        } catch {
          /* store unavailable (SSR / very early) — nothing to reset */
        }
      },

      setLoading: (loading: boolean) => {
        set({ isLoading: loading });
      },

      setUser: (user: User | null, isAdmin?: boolean, subscription?: SubscriptionInfo | null) => {
        set((prev) => ({
          user,
          isAuthenticated: Boolean(user),
          isAdmin: isAdmin ?? false,
          isLoading: false,
          isAuthResolved: true,
          // Preserve existing subscription when not explicitly provided.
          // undefined = "not specified" → keep previous; null = "explicitly clear".
          subscription: subscription === undefined ? (user ? prev.subscription : null) : subscription,
        }));
      },

      setAuthResolved: (resolved: boolean) => {
        set({ isAuthResolved: resolved });
      },
    }),
    {
      name: "orcabot-auth",
      partialize: (state) => ({
        user: state.user,
        isAuthenticated: state.isAuthenticated,
        isAdmin: state.isAdmin,
        subscription: state.subscription,
        // Note: isAuthResolved is intentionally NOT persisted - it should be
        // computed fresh each page load to avoid race conditions with hydration
      }),
      onRehydrateStorage: () => (state) => {
        // After hydration completes, if we have a valid user from localStorage,
        // mark auth as resolved immediately (no need to call /users/me)
        if (state?.isAuthenticated && state?.user) {
          state.isAuthResolved = true;
        }
      },
    }
  )
);

/**
 * Hook to get auth headers for API calls
 */
export function useAuthHeaders(): Record<string, string> {
  const user = useAuthStore((state) => state.user);

  if (!user) {
    return {};
  }

  return {
    "X-User-ID": user.id,
    "X-User-Email": encodeHeaderValue(user.email),
    "X-User-Name": encodeHeaderValue(user.name),
    ...surfaceHeader(),
  };
}

/**
 * Get auth headers outside of React (for API client)
 */
export function getAuthHeaders(): Record<string, string> {
  const state = useAuthStore.getState();

  if (!state.user) {
    return {};
  }

  return {
    "X-User-ID": state.user.id,
    "X-User-Email": encodeHeaderValue(state.user.email),
    "X-User-Name": encodeHeaderValue(state.user.name),
    ...surfaceHeader(),
  };
}
