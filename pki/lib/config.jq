# Validate the common configuration, then expand its fixed identity roles.
def valid_cn: type == "string" and test("^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$");
def valid_san: type == "string" and test("^[A-Za-z0-9][A-Za-z0-9.-]{0,252}$");
def valid_hours: type == "number" and . == floor and . > 0 and . <= 876000;
def server: .commonName | valid_cn;
def valid_identity($kind):
  type == "object" and (keys == ["commonName","sans"]) and
  (.commonName | valid_cn) and (.sans | type == "array") and
  (if $kind == "server" then (.sans | length > 0 and all(.[]; valid_san) and length == (map(ascii_downcase) | unique | length)) else .sans == [] end);
if (type == "object" and (keys == ["identities","leafValidityHours","renewalWarningHours","rootValidityHours"]) and
    (.rootValidityHours | valid_hours) and (.leafValidityHours | valid_hours) and (.renewalWarningHours | valid_hours) and
    .rootValidityHours > .leafValidityHours and .leafValidityHours > .renewalWarningHours and
    (.identities | type == "object" and keys == ["coreClient","fleetServer","ingressClient","ingressServer"]) and
    (.identities.fleetServer | valid_identity("server")) and (.identities.ingressServer | valid_identity("server")) and
    (.identities.coreClient | valid_identity("client")) and (.identities.ingressClient | valid_identity("client")) and
    .identities.coreClient.commonName != .identities.ingressClient.commonName)
then . else error("Invalid PKI configuration") end |
. as $config |
(if $topology == "single" then ["local"] elif $topology == "dual" then ["server","client"] elif $topology == "three" then ["fleet","ingress","client"] else error("Invalid topology") end) as $roots |
{rootValidityHours,leafValidityHours,renewalWarningHours,roots: $roots,
 identities: ([ ["fleetServer","fleet/server","server","fleet"], ["ingressServer","ingress/server","server","ingress"], ["coreClient","core/client","client","client"], ["ingressClient","ingress/client","client","client"] ] |
 map(. as $r | {id:$r[0],path:$r[1],role:$r[2],issuer:(if $topology == "single" then "local" elif $r[2] == "client" then "client" elif $topology == "dual" then "server" else $r[3] end)} + $config.identities[$r[0]]))}
