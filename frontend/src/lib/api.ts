import axios from "axios";

export const api = axios.create({
  baseURL: "/api/v1",
  headers: { "Content-Type": "application/json" },
});

api.interceptors.request.use((config) => {
  const token = localStorage.getItem("auth_token");
  if (token) {
    config.headers.Authorization = `Bearer ${token}`;
  }
  return config;
});

api.interceptors.response.use(
  (response) => response,
  (error) => {
    if (error.response?.status === 401 && !error.config?.url?.includes("/auth/login")) {
      localStorage.removeItem("auth_token");
      window.location.href = "/login";
    }
    return Promise.reject(error);
  }
);

/**
 * Extract array from a paginated API response.
 * Backend returns: { sources: [...], total, page, page_size }
 * This helper finds the array property in the response object.
 * If the response is already an array, returns it as-is.
 */
export function extractList<T>(data: unknown, key?: string): T[] {
  if (Array.isArray(data)) return data;
  if (!data || typeof data !== "object") return [];
  const body = data as Record<string, unknown>;
  if (key && Array.isArray(body[key])) return body[key] as T[];
  // Auto-detect: find the first array property
  for (const value of Object.values(body)) {
    if (Array.isArray(value)) return value;
  }
  return [];
}

/**
 * Fetch a list endpoint and automatically extract the array.
 * Usage: fetchList("/sources") or fetchList("/sources", "sources")
 */
export async function fetchList<T>(url: string, key?: string, params?: Record<string, unknown>): Promise<T[]> {
  const { data } = await api.get(url, { params });
  return extractList<T>(data, key);
}

/**
 * Fetch every page of a paginated list endpoint (`page`, `page_size`,
 * `total_pages`), so lists and counts aren't silently cut at the first 50.
 * Any failed page rejects: a partial list would look like a complete one.
 */
export async function fetchAll<T>(url: string, key: string, pageSize = 100): Promise<T[]> {
  const all: T[] = [];
  for (let page = 1; ; page++) {
    const { data } = await api.get(url, { params: { page, page_size: pageSize } });
    all.push(...extractList<T>(data, key));
    if (!(page < (data?.total_pages ?? 1))) return all;
  }
}
