------------------------------ MODULE DomainRoutes ------------------------------
(*
 The custom domains of one environment that its cell delivers by operator, as domain
 changes (#1628). A domain change carries the environment's whole list of custom domains,
 each routed to an app. A release is a set of apps; a deploy carries the newest list and
 renders the domains of the apps its release has, leaving the others out. A change asked for
 while a deploy is in flight waits for it, and renders on the release the environment serves
 once the deploy ended, which is the deploy's when it succeeded and the older one when it
 failed. PendingConfiguration checks how the operations fold, supersede and start; this
 module abstracts that to one deploy in flight and one change waiting, and checks what the
 list holds.

 The rules this module checks:
   - the list is every domain of the environment that is active or being provisioned,
     whatever apps the release the change is checked against has. Building it from the
     apps of that release (the candidate: the deploy in flight, else the served one) drops
     the domain of an app the candidate lacks, and when the candidate's deploy fails, the
     change renders on the served release without that active domain;
   - before a domain is added, its app is checked against the candidate release, and a
     domain of an app it lacks fails before anything is asked for;
   - a change renders an entry of an app the served release lacks only when the entry's
     domain is active, by leaving it out; an entry of a domain that is not active yet is
     refused, and the change fails with every domain it was adding;
   - a domain that fails, by its change or by the provisioning timeout, asks for a change
     without it. That request may fail (a write to the registration, the database), and
     nothing asks again, so the failed change can stay the newest list;
   - a deploy renders the newest list without the domains the store no longer lists as
     active or being provisioned: one that failed, or whose row was deleted, since the list
     was recorded;
   - a removed domain is deleted once a change without it succeeded.

 Invariants:
   - ActiveKeepsItsRoute: an active domain whose app the served release has is routed;
   - DeployRendersOnlyListedDomains: no deploy rendered a domain the store did not list.

 Mutants (constants that turn one rule off, each with a configuration that expects the
 invariant it breaks to be violated):
   - WholeList = FALSE builds the list from the candidate's apps (ActiveKeepsItsRoute);
   - StoreFilter = FALSE renders a deploy's list as it was recorded
     (DeployRendersOnlyListedDomains).
*)
EXTENDS Naturals, FiniteSets

CONSTANTS
  MaxDeploys,     \* deploys asked for in a behaviour
  MaxChanges,     \* domain changes asked for by an add or a removal
  WholeList,      \* the list holds every domain, not only those of the candidate's apps
  StoreFilter     \* a deploy leaves out what the store no longer lists

Apps == {"api", "web"}
Hosts == {"x", "y"}
HostApp == [h \in Hosts |-> IF h = "x" THEN "web" ELSE "api"]
Releases == {{"api", "web"}, {"api"}}
Statuses == {"none", "provisioning", "active", "failed", "removing"}
NoDeploy == [on |-> FALSE, apps |-> {}, list |-> {}]
NoChange == [on |-> FALSE, list |-> {}]

VARIABLES
    status,     \* each domain's row: none when it does not exist
    served,     \* the revision the environment serves: its release's apps and its list
    inflight,   \* the deploy in flight, with the list it carries
    pend,       \* the domain change that waits for its turn
    desired,    \* the newest list asked for: what the next deploy carries
    deploys,
    changes,
    unlisted    \* a deploy rendered a domain the store did not list

vars == <<status, served, inflight, pend, desired, deploys, changes, unlisted>>

Listed == {g \in Hosts : status[g] \in {"active", "provisioning"}}
CandApps == IF inflight.on THEN inflight.apps ELSE served.apps
ListOf(S) == IF WholeList THEN S ELSE {g \in S : HostApp[g] \in CandApps}
Routed == {g \in served.list : HostApp[g] \in served.apps}

Ask(list) ==
    /\ pend' = [on |-> TRUE, list |-> list]
    /\ desired' = list

\* Domains of S fail with st as their rows; a change without them is asked for when the newest
\* list still carries one, and that request may fail. The change waiting is idle otherwise.
FailWith(S, st, idle) ==
    LET left == {g \in Hosts : st[g] \in {"active", "provisioning"}}
    IN /\ status' = st
       /\ \/ /\ desired \cap S # {}
             /\ Ask(ListOf(left))
          \/ /\ pend' = idle
             /\ UNCHANGED desired

Init ==
    /\ status = [h \in Hosts |-> "none"]
    /\ served = [apps |-> {"api", "web"}, list |-> {}]
    /\ inflight = NoDeploy
    /\ pend = NoChange
    /\ desired = {}
    /\ deploys = 0
    /\ changes = 0
    /\ unlisted = FALSE

\* A domain is verified (again, after it failed) and claimed for provisioning.
Claim(h) ==
    /\ status[h] \in {"none", "failed"}
    /\ status' = [status EXCEPT ![h] = "provisioning"]
    /\ UNCHANGED <<served, inflight, pend, desired, deploys, changes, unlisted>>

\* The provisioner asks for the change that adds h.
RequestAdd(h) ==
    /\ status[h] = "provisioning"
    /\ h \notin desired
    /\ changes < MaxChanges
    /\ changes' = changes + 1
    /\ IF HostApp[h] \notin CandApps
         THEN /\ FailWith({h}, [status EXCEPT ![h] = "failed"], pend)
         ELSE /\ Ask(ListOf(Listed))
              /\ UNCHANGED status
    /\ UNCHANGED <<served, inflight, deploys, unlisted>>

\* The provisioning of h takes too long, and the health checker fails it.
Timeout(h) ==
    /\ status[h] = "provisioning"
    /\ FailWith({h}, [status EXCEPT ![h] = "failed"], pend)
    /\ UNCHANGED <<served, inflight, deploys, changes, unlisted>>

\* The owner removes an active domain; the provisioner asks for the change without it.
Remove(h) ==
    /\ status[h] = "active"
    /\ changes < MaxChanges
    /\ changes' = changes + 1
    /\ status' = [status EXCEPT ![h] = "removing"]
    /\ Ask(ListOf(Listed \ {h}))
    /\ UNCHANGED <<served, inflight, deploys, unlisted>>

Deploy(apps) ==
    /\ ~inflight.on
    /\ deploys < MaxDeploys
    /\ deploys' = deploys + 1
    /\ LET list == IF StoreFilter THEN desired \cap Listed ELSE desired
       IN /\ inflight' = [on |-> TRUE, apps |-> apps, list |-> list]
          /\ unlisted' = (unlisted \/ ~(list \subseteq Listed))
    /\ UNCHANGED <<status, served, pend, desired, changes>>

DeployEnds(ok) ==
    /\ inflight.on
    /\ inflight' = NoDeploy
    /\ served' = IF ok THEN [apps |-> inflight.apps, list |-> inflight.list] ELSE served
    /\ UNCHANGED <<status, pend, desired, deploys, changes, unlisted>>

\* The waiting change renders on the served release, and its revision is applied or not.
ChangeEnds(applied) ==
    /\ pend.on
    /\ ~inflight.on
    /\ LET refused == {g \in pend.list : HostApp[g] \notin served.apps /\ status[g] # "active"}
           adding == {g \in pend.list : status[g] = "provisioning"}
           ok == applied /\ refused = {}
       IN IF ok
            THEN /\ served' = [served EXCEPT !.list = pend.list]
                 /\ status' = [g \in Hosts |->
                        CASE g \in adding -> "active"
                          [] status[g] = "removing" /\ g \notin pend.list -> "none"
                          [] OTHER -> status[g]]
                 /\ pend' = NoChange
                 /\ UNCHANGED desired
            ELSE /\ served' = served
                 /\ \/ /\ adding = {}
                       /\ pend' = NoChange
                       /\ UNCHANGED <<status, desired>>
                    \/ /\ adding # {}
                       /\ FailWith(adding, [g \in Hosts |-> IF g \in adding THEN "failed" ELSE status[g]], NoChange)
    /\ UNCHANGED <<inflight, deploys, changes, unlisted>>

Next ==
    \/ \E h \in Hosts : Claim(h) \/ RequestAdd(h) \/ Timeout(h) \/ Remove(h)
    \/ \E r \in Releases : Deploy(r)
    \/ \E ok \in BOOLEAN : DeployEnds(ok)
    \/ \E applied \in BOOLEAN : ChangeEnds(applied)

SafetySpec == Init /\ [][Next]_vars

TypeOK ==
    /\ status \in [Hosts -> Statuses]
    /\ served.apps \in Releases /\ served.list \subseteq Hosts
    /\ inflight.on \in BOOLEAN /\ inflight.list \subseteq Hosts
    /\ pend.on \in BOOLEAN /\ pend.list \subseteq Hosts
    /\ desired \subseteq Hosts
    /\ deploys \in 0..MaxDeploys
    /\ unlisted \in BOOLEAN

ActiveKeepsItsRoute ==
    \A h \in Hosts : (status[h] = "active" /\ HostApp[h] \in served.apps) => h \in Routed

DeployRendersOnlyListedDomains == ~unlisted

=============================================================================
