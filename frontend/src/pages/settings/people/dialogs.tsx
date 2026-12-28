import { useState, type FormEvent, type ReactNode } from "react";
import { useMutation, useQueryClient } from "@tanstack/react-query";
import { api } from "@/lib/api";
import { formatApiDetail } from "@/lib/api-errors";
import { notify } from "@/lib/toast";
import { Button } from "@/components/ui/button";
import { Dialog, DialogBody, DialogContent, DialogDescription, DialogFooter, DialogHeader, DialogTitle } from "@/components/ui/dialog";
import { InlineAlert } from "@/components/ui/inline-alert";
import { Input } from "@/components/ui/input";
import { FormField } from "@/pages/connectors/components/FormField";
import type { Customer, Person } from "./api";
import { RightsFields, type Rights } from "./RightsFields";

const strong = (p: string) => p.length >= 8 && /[A-Z]/.test(p) && /[a-z]/.test(p) && /\d/.test(p);
const PASSWORD_HINT = "At least 8 characters with an upper case letter, a lower case letter and a digit. Ask them to change it after the first sign-in.";

interface FormProps {
  title: string;
  description: string;
  submit: string;
  done: string;
  ready: boolean;
  send: () => Promise<unknown>;
  onClose: () => void;
  children: ReactNode;
}

function FormDialog({ title, description, submit, done, ready, send, onClose, children }: FormProps) {
  const queryClient = useQueryClient();
  const save = useMutation({
    mutationFn: send,
    onSuccess: () => {
      queryClient.invalidateQueries({ queryKey: ["people"] });
      notify.success(done);
      onClose();
    },
  });
  const onSubmit = (e: FormEvent) => {
    e.preventDefault();
    if (ready) save.mutate();
  };
  return (
    <Dialog open onOpenChange={(open) => !open && !save.isPending && onClose()}>
      <DialogContent className="max-w-lg">
        <DialogHeader>
          <DialogTitle>{title}</DialogTitle>
          <DialogDescription>{description}</DialogDescription>
        </DialogHeader>
        <form className="contents" onSubmit={onSubmit}>
          <DialogBody className="space-y-4">
            {children}
            {save.isError && <InlineAlert tone="error" title="That didn't work">{formatApiDetail(save.error)}</InlineAlert>}
          </DialogBody>
          <DialogFooter>
            <Button type="button" variant="outline" onClick={onClose} disabled={save.isPending}>Cancel</Button>
            <Button type="submit" loading={save.isPending} disabled={!ready}>{submit}</Button>
          </DialogFooter>
        </form>
      </DialogContent>
    </Dialog>
  );
}

export function AddPersonDialog({ onClose }: { onClose: () => void }) {
  const [form, setForm] = useState({ username: "", email: "", first_name: "", last_name: "", password: "" });
  const [rights, setRights] = useState<Rights>({ is_superuser: false, bank_id: null, of_installation: false, roles: ["viewer"] });
  const field = (key: keyof typeof form) => ({ value: form[key], onChange: (e: { target: { value: string } }) => setForm({ ...form, [key]: e.target.value }) });
  return (
    <FormDialog
      title="Add a person"
      description="They sign in with the user name or the email address and the password you set here."
      submit="Add"
      done="Person added"
      ready={form.username.trim().length >= 3 && form.email.includes("@") && strong(form.password)}
      send={() => api.post("/people", {
        username: form.username.trim(), email: form.email.trim(), password: form.password,
        first_name: form.first_name.trim() || null, last_name: form.last_name.trim() || null, ...rights,
      })}
      onClose={onClose}
    >
      <div className="grid gap-4 sm:grid-cols-2">
        <FormField label="First name" optional>{(c) => <Input {...c} {...field("first_name")} maxLength={255} autoComplete="off" />}</FormField>
        <FormField label="Last name" optional>{(c) => <Input {...c} {...field("last_name")} maxLength={255} autoComplete="off" />}</FormField>
      </div>
      <FormField label="User name" required>{(c) => <Input {...c} {...field("username")} maxLength={255} autoComplete="off" autoCapitalize="off" spellCheck={false} />}</FormField>
      <FormField label="Email address" required hint="A sign-in service recognises them by this address.">{(c) => <Input {...c} {...field("email")} type="email" autoComplete="off" />}</FormField>
      <FormField label="First password" required hint={PASSWORD_HINT}>{(c) => <Input {...c} {...field("password")} type="password" maxLength={72} autoComplete="new-password" />}</FormField>
      <RightsFields value={rights} onChange={setRights} />
    </FormDialog>
  );
}

export function RightsDialog({ person, own, onClose }: { person: Person; own: boolean; onClose: () => void }) {
  const [rights, setRights] = useState<Rights>({ is_superuser: person.is_superuser, bank_id: person.bank_id, of_installation: person.of_installation, roles: person.roles.filter((r) => r !== "superadmin") });
  return (
    <FormDialog
      title={`What ${person.username} may do`}
      description="Counts from their next click on, also while they are signed in."
      submit="Save"
      done="Rights changed"
      ready
      send={() => api.patch(`/people/${person.user_id}`, own ? { bank_id: rights.bank_id, of_installation: rights.of_installation, roles: rights.roles } : rights)}
      onClose={onClose}
    >
      <RightsFields value={rights} onChange={setRights} own={own} />
    </FormDialog>
  );
}

export function PasswordDialog({ person, onClose }: { person: Person; onClose: () => void }) {
  const [password, setPassword] = useState("");
  return (
    <FormDialog
      title={`New password for ${person.username}`}
      description="Signs them out everywhere and opens the account again if wrong passwords locked it."
      submit="Set password"
      done="Password set"
      ready={strong(password)}
      send={() => api.post(`/people/${person.user_id}/password`, { password })}
      onClose={onClose}
    >
      <FormField label="New password" required hint={PASSWORD_HINT}>
        {(c) => <Input {...c} value={password} onChange={(e) => setPassword(e.target.value)} type="password" maxLength={72} autoComplete="new-password" />}
      </FormField>
    </FormDialog>
  );
}

export function CustomerDialog({ customer, onClose }: { customer?: Customer; onClose: () => void }) {
  const [name, setName] = useState(customer?.name ?? "");
  return (
    <FormDialog
      title={customer ? "Name this customer" : "Add a customer"}
      description="Each customer sees only its own sources, destinations, connections and rules. If only your own company uses this installation, you need no customers: choose This installation for each person."
      submit={customer ? "Save" : "Add"}
      done={customer ? "Name saved" : "Customer added"}
      ready={!!name.trim()}
      send={() => (customer ? api.put(`/people/customers/${customer.bank_id}`, { name: name.trim() }) : api.post("/people/customers", { name: name.trim() }))}
      onClose={onClose}
    >
      <FormField label="Name" required>{(c) => <Input {...c} value={name} onChange={(e) => setName(e.target.value)} maxLength={255} autoComplete="off" />}</FormField>
    </FormDialog>
  );
}
