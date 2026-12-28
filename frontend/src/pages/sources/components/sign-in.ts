/** Where the stored password would be sent, and how well that is checked. The server asks for it again when this changes. */
export const signIn = (f: Record<string, unknown>) =>
  JSON.stringify([
    f.host,
    f.port,
    f.username,
    f.ssl_enabled && [f.ssl_mode, f.ssl_ca_cert, f.ssl_client_cert],
    f.ssh_enabled && [f.tunnel_host, f.tunnel_port, f.tunnel_username, f.tunnel_host_key],
    f.members,
    String(f.extra_uri_params ?? "").split("&").filter((p) => p.toLowerCase().startsWith("auth")),
  ]);
