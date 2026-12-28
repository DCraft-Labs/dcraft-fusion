import { useEffect, useState } from "react";

const TOAST_LIMIT = 5;
const TOAST_REMOVE_DELAY = 4000;
/** Errors stay longer: they usually carry the next step. */
const TOAST_ERROR_DELAY = 7000;

/** `destructive` and `error` are the same error variant. */
export type ToastVariant = "default" | "success" | "info" | "warning" | "destructive" | "error";

export interface Toast {
  id: string;
  title?: string;
  description?: string;
  variant?: ToastVariant;
  open: boolean;
}

type ToastInput = Omit<Toast, "id" | "open">;

type Listener = (toasts: Toast[]) => void;

let toasts: Toast[] = [];
const listeners: Set<Listener> = new Set();

function notify() {
  listeners.forEach((l) => l([...toasts]));
}

let count = 0;
function genId() {
  return String(++count);
}

function addToast(input: ToastInput) {
  const id = genId();
  toasts = [{ ...input, id, open: true }, ...toasts].slice(0, TOAST_LIMIT);
  notify();

  const isError = input.variant === "destructive" || input.variant === "error";
  setTimeout(() => {
    toasts = toasts.map((t) => (t.id === id ? { ...t, open: false } : t));
    notify();
    setTimeout(() => {
      toasts = toasts.filter((t) => t.id !== id);
      notify();
    }, 300);
  }, isError ? TOAST_ERROR_DELAY : TOAST_REMOVE_DELAY);
}

export function toast(input: ToastInput) {
  addToast(input);
}

export function useToast() {
  const [state, setState] = useState<Toast[]>([...toasts]);

  useEffect(() => {
    listeners.add(setState);
    return () => {
      listeners.delete(setState);
    };
  }, []);

  return {
    toasts: state,
    toast: (input: ToastInput) => addToast(input),
    dismiss: (id: string) => {
      toasts = toasts.map((t) => (t.id === id ? { ...t, open: false } : t));
      notify();
    },
  };
}
