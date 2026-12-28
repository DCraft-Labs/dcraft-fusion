import { create } from "zustand";
import { api } from "@/lib/api";

interface User {
  user_id: string;
  email: string;
  name: string;
  first_name?: string;
  last_name?: string;
  username?: string;
  role: string;
  is_superuser: boolean;
  permissions: string[];
}

interface AuthState {
  user: User | null;
  token: string | null;
  isAuthenticated: boolean;
  isLoading: boolean;
  login: (email: string, password: string) => Promise<void>;
  logout: () => void;
  loadUser: () => Promise<void>;
}

export const useAuthStore = create<AuthState>((set) => ({
  user: null,
  token: localStorage.getItem("auth_token"),
  isAuthenticated: !!localStorage.getItem("auth_token"),
  isLoading: false,

  login: async (email, password) => {
    set({ isLoading: true });
    try {
      const { data } = await api.post("/auth/login", { username: email, password });
      localStorage.setItem("auth_token", data.access_token);
      set({ token: data.access_token, isAuthenticated: true });
      // Fetch full user profile (with computed `role`) so role-gated UI
      // (e.g. SettingsPage cards) renders correctly immediately after login.
      try {
        const { data: me } = await api.get("/auth/me");
        set({ user: me });
      } catch {
        // token is valid but /auth/me failed; leave user null — ProtectedRoute
        // still allows navigation; SettingsPage will fall back to "viewer".
      }
    } finally {
      set({ isLoading: false });
    }
  },

  logout: () => {
    localStorage.removeItem("auth_token");
    set({ user: null, token: null, isAuthenticated: false });
  },

  loadUser: async () => {
    try {
      const { data } = await api.get("/auth/me");
      set({ user: data, isAuthenticated: true });
    } catch (err) {
      // Only a rejected token signs the user out; an outage or a 500 must not.
      if ((err as { response?: { status?: number } })?.response?.status !== 401) return;
      localStorage.removeItem("auth_token");
      set({ user: null, token: null, isAuthenticated: false });
    }
  },
}));
