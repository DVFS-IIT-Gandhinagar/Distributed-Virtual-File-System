package domain

// ClientIDHeader carries the ID of the running client on every fileserver RPC. One user can
// run several clients, so the username cannot tell them apart.
const ClientIDHeader = "x-dvfs-client-id"
