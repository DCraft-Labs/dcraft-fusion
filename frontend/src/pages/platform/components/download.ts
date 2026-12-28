import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";

/** Asks the server for a file with the sign-in of this session and saves it. */
export async function downloadFile(url: string, name: string, params?: Record<string, unknown>): Promise<void> {
  try {
    const { data } = await api.get<Blob>(url, { params, responseType: "blob" });
    const link = document.createElement("a");
    link.href = URL.createObjectURL(data);
    link.download = name;
    link.click();
    setTimeout(() => URL.revokeObjectURL(link.href), 10_000);
  } catch (err) {
    notify.error("The file could not be made", { description: formatApiDetail(err) });
  }
}
