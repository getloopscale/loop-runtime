---------------------------- MODULE ApplyProtocol ----------------------------
\* The operator's apply protocol (#1071), around server side apply: the journal
\* and its conditional updates, the create-uid webhook, the API server, and the
\* other writers of the cell.
\*
\* Actors:
\*   - two operator processes: an old leader that can pause at any step and a
\*     new one that recovers (P1 and P2 where both act);
\*   - the create-uid webhook, with the fence on the journal;
\*   - the API server, with admission and storage as separate steps, a lost
\*     answer, an internal retry of the webhook call, and a crash between the
\*     fence's update and storage;
\*   - KEDA and the HPA controller, writers of /scale;
\*   - Argo Rollouts, which writes the weights before its status;
\*   - cert-manager, which issues the Secret a Certificate derives;
\*   - an external deleter and the garbage collector.
\*
\* The model has seven parts, one per protocol of the operator. They share no
\* variable: in the implementation they share only the journal ConfigMap, whose
\* conditional updates are atomic steps here. Parts selects which parts move;
\* the others stay at their initial state. With independent parts, a property of
\* one part holds in the composition exactly when it holds for that part alone,
\* and the reachable states of the composition are the product of each part's
\* (over 10^11 at the quick bounds). So every profile checks each part alone:
\* quick at small bounds, deep at larger ones.
\*
\* Each Guard* constant is one guard the fourth review asked for. TRUE models
\* the candidate guard, FALSE the code reviewed at 71c439cd4. With every guard
\* TRUE the properties hold; each configuration with one guard FALSE reproduces
\* one P0 of the review as a TLC counterexample. The guards are candidates, not
\* the final design.
EXTENDS Naturals, FiniteSets

CONSTANTS
  Parts,
  \* Bounds: installations of a protection, writes of the paused Rollout.
  MaxInstallations, MaxWrites,
  \* CREATE (P0 1 and the fence).
  GuardEvidenceBeforeRead, FenceCheckOpen, FenceConditionalAbort,
  \* Issuance (P0 2 and 3).
  GuardProvenance, GuardIssuanceIdentity, GuardReferenceSerialized,
  GuardExpectAtBegin, GuardDrainDerived, SecretOwnerReference,
  \* Protection (P0 4 and 5).
  GuardServeLive, GuardInstallation,
  \* Scale (P0 6 and 7).
  GuardTargetOnDeleteRead, GuardReservation,
  \* Canary (P0 8 and 9).
  GuardExactSafeStep, GuardPauseSameRead,
  \* Port change (P0 10).
  GuardPathKey

AllParts == {"create", "issuance", "protection", "scale", "canary", "pause", "port"}
ASSUME Parts \subseteq AllParts

Procs == {"P1", "P2"}

\* The variables of every part, described with each part below.
VARIABLES
  cOp,     \* journal state: none, open, admitted, aborted, done
  cReq,    \* request: none, held (begun, not sent), dropped, inflight,
           \* admitted (by the webhook), stored, refused, crashed
  cObj,    \* the object the request would store: absent, live, deleted
  cAudit,  \* terminal audit event: none, 2xx, 4xx, 5xx, lost (never delivered)
  cInv,    \* the object's UID is in the inventory
  rStep,   \* the recovering process: idle, read (it read the object)
  rSeen    \* what that read found: absent, live

VARIABLES
  iCert,    \* none, A, gone, B, Bgone
  iSec,     \* none, S1, S2, SF
  iRef,     \* another live Certificate names the Secret
  iJ,       \* issuance in the journal: none, expected, S1, S2, SF (bound)
  iOp,      \* operator: none, begun (CREATE of A recorded), created, expected
  iCm,      \* cert-manager write decided and not stored: none, A, B
  iPrune,   \* prune: idle, or the Secret UID it read and will delete
  iAbsent,  \* the operator confirmed the absence of everything it created
  iVictim   \* the prune deleted a Secret that was not A's, or still named

VARIABLES
  pObj,      \* live, terminating, gone
  pDel,      \* the prune's DELETE: none, inflight, ended
  pKey,      \* the installation of the protection in the journal, 0 for none
  pNext,     \* installations so far
  pSnap,     \* per process: the installation it read and will retire, 0 none
  pBelief,   \* per process: the installation it installed and still relies on
  pExternal, \* the external deleter deleted the object
  pViolated  \* an object some process relies on went away by the operator

VARIABLES
  sTarget,   \* per autoscaler: the workload it scales, or none
  sStep,     \* per process: idle, checked, retired, done
  sResv,     \* the reservation of the handoff of A: none or a process
  sForeign   \* the operator deleted an autoscaler of another workload

VARIABLES
  kStep,    \* the step Argo is at
  kStatus,  \* the step Argo's status names
  kObject,  \* the weighted object: none, w0 (all to stable), w20, w50
  kPaused,  \* the recovery's pause is in force
  kRec,     \* recovery: idle, started, recreated, resumed, returned
  kSafe,    \* the last step verified safe, 0 none
  kFinal    \* the step the recovery ended on, 0 none

VARIABLES
  qPaused, \* spec.paused
  qOther,  \* another actor holds a pause
  qRV,     \* the Rollout's resourceVersion (bounded)
  qRec,    \* recovery: idle, checked, kept, done
  qSnap    \* the resourceVersion of the read that found no other holder

VARIABLES
  tRoute,    \* where the route sends traffic
  tBackends, \* backends that exist
  tRev,      \* the revision the operator applies
  tPc,       \* the process: start, prepare, prepared, promoted, routed, done
  tSt,       \* journal: none, promoted, routed
  tChange,   \* journal: the change the step was reached for, none, AB, BC
  tCut       \* the prune removed the backend the route sends traffic to

createVars == <<cOp, cReq, cObj, cAudit, cInv, rStep, rSeen>>
issuanceVars == <<iCert, iSec, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>
protectionVars == <<pObj, pDel, pKey, pNext, pSnap, pBelief, pExternal, pViolated>>
scaleVars == <<sTarget, sStep, sResv, sForeign>>
canaryVars == <<kStep, kStatus, kObject, kPaused, kRec, kSafe, kFinal>>
pauseVars == <<qPaused, qOther, qRV, qRec, qSnap>>
portVars == <<tRoute, tBackends, tRev, tPc, tSt, tChange, tCut>>

\* Each action of a part moves only when the part is selected, and leaves the
\* other parts alone.
COn == "create" \in Parts /\ UNCHANGED <<issuanceVars, protectionVars, scaleVars, canaryVars, pauseVars, portVars>>
IOn == "issuance" \in Parts /\ UNCHANGED <<createVars, protectionVars, scaleVars, canaryVars, pauseVars, portVars>>
POn == "protection" \in Parts /\ UNCHANGED <<createVars, issuanceVars, scaleVars, canaryVars, pauseVars, portVars>>
SOn == "scale" \in Parts /\ UNCHANGED <<createVars, issuanceVars, protectionVars, canaryVars, pauseVars, portVars>>
KOn == "canary" \in Parts /\ UNCHANGED <<createVars, issuanceVars, protectionVars, scaleVars, pauseVars, portVars>>
QOn == "pause" \in Parts /\ UNCHANGED <<createVars, issuanceVars, protectionVars, scaleVars, canaryVars, portVars>>
TOn == "port" \in Parts /\ UNCHANGED <<createVars, issuanceVars, protectionVars, scaleVars, canaryVars, pauseVars>>

-----------------------------------------------------------------------------
\* Part "create": one CREATE of the operator, its webhook fence and its
\* recovery (P0 1, the fence, and progress without terminal proof).

CInit ==
  /\ cOp = "none" /\ cReq = "none" /\ cObj = "absent" /\ cAudit = "none"
  /\ cInv = FALSE /\ rStep = "idle" /\ rSeen = "absent"

\* The old leader records the CREATE; it then sends it, or dies before.
CBegin ==
  /\ COn
  /\ cOp = "none"
  /\ cOp' = "open" /\ cReq' = "held"
  /\ UNCHANGED <<cObj, cAudit, cInv, rStep, rSeen>>

CSend ==
  /\ COn
  /\ cReq = "held"
  /\ cReq' = "inflight"
  /\ UNCHANGED <<cOp, cObj, cAudit, cInv, rStep, rSeen>>

CDie ==
  /\ COn
  /\ cReq = "held"
  /\ cReq' = "dropped"
  /\ UNCHANGED <<cOp, cObj, cAudit, cInv, rStep, rSeen>>

\* The webhook's fence: open to admitted, one conditional update. The API
\* server may call the webhook again for the same request (CRetryAdmit); the
\* fence accepts the same object again.
CAdmit ==
  /\ COn
  /\ cReq = "inflight"
  /\ FenceCheckOpen => cOp = "open"
  /\ cOp' = IF cOp = "open" THEN "admitted" ELSE cOp
  /\ cReq' = "admitted"
  /\ UNCHANGED <<cObj, cAudit, cInv, rStep, rSeen>>

CDeny ==
  /\ COn
  /\ cReq = "inflight"
  /\ FenceCheckOpen /\ cOp # "open"
  /\ cReq' = "refused"
  /\ cAudit' \in {"4xx", "lost"}
  /\ UNCHANGED <<cOp, cObj, cInv, rStep, rSeen>>

CRetryAdmit ==
  /\ COn
  /\ cReq = "admitted" /\ cOp = "admitted"
  /\ UNCHANGED createVars

\* The fence's update lands and its answer is lost: the API server fails the
\* call (failurePolicy Fail) and stores nothing.
CAdmitAnswerLost ==
  /\ COn
  /\ cReq = "inflight" /\ cOp = "open"
  /\ cOp' = "admitted" /\ cReq' = "crashed"
  /\ cAudit' \in {"5xx", "lost"}
  /\ UNCHANGED <<cObj, cInv, rStep, rSeen>>

\* After admission: storage, a refusal by another step (a later webhook, the
\* name taken), or a crash of the API server before storage.
CPersist ==
  /\ COn
  /\ cReq = "admitted"
  /\ cReq' = "stored" /\ cObj' = "live"
  /\ cAudit' \in {"2xx", "lost"}
  /\ UNCHANGED <<cOp, cInv, rStep, rSeen>>

CRefuse ==
  /\ COn
  /\ cReq = "admitted"
  /\ cReq' = "refused"
  /\ cAudit' \in {"4xx", "lost"}
  /\ UNCHANGED <<cOp, cObj, cInv, rStep, rSeen>>

CCrash ==
  /\ COn
  /\ cReq = "admitted"
  /\ cReq' = "crashed" /\ cAudit' = "lost"
  /\ UNCHANGED <<cOp, cObj, cInv, rStep, rSeen>>

CExternalDelete ==
  /\ COn
  /\ cObj = "live"
  /\ cObj' = "deleted"
  /\ UNCHANGED <<cOp, cReq, cAudit, cInv, rStep, rSeen>>

\* Resolve in the new leader: it reads the object, then the audit log, then
\* decides. Head code: a 2xx event completes the CREATE and records the object
\* only if the earlier read found it. GuardEvidenceBeforeRead: the UID the
\* event names is recorded whatever the earlier read said.
RRead ==
  /\ COn
  /\ rStep = "idle" /\ cOp \in {"open", "admitted"}
  /\ rStep' = "read"
  /\ rSeen' = IF cObj = "live" THEN "live" ELSE "absent"
  /\ UNCHANGED <<cOp, cReq, cObj, cAudit, cInv>>

RDecide ==
  /\ COn
  /\ rStep = "read"
  /\ rStep' = "idle"
  /\ UNCHANGED <<rSeen, cReq, cObj, cAudit>>
  /\ CASE cOp \notin {"open", "admitted"} ->
            UNCHANGED <<cOp, cInv>>
       [] cAudit = "2xx" ->
            /\ cOp' = "done"
            /\ cInv' = IF GuardEvidenceBeforeRead THEN TRUE ELSE rSeen = "live"
       [] cAudit \in {"4xx", "5xx"} ->
            /\ cOp' = "done" /\ UNCHANGED cInv
       \* No terminal event: the conditional update from open to aborted.
       [] OTHER ->
            /\ cOp' = IF cOp = "open" \/ ~FenceConditionalAbort THEN "aborted" ELSE cOp
            /\ UNCHANGED cInv

CNext ==
  \/ CBegin \/ CSend \/ CDie \/ CAdmit \/ CDeny \/ CRetryAdmit \/ CAdmitAnswerLost
  \/ CPersist \/ CRefuse \/ CCrash \/ CExternalDelete \/ RRead \/ RDecide

\* An aborted CREATE never leaves an object behind.
NeverStoredAfterAbort == cOp = "aborted" => cObj # "live"
\* A CREATE ended as applied records what it stored.
NoOrphanCreate == (cOp = "done" /\ cObj = "live") => cInv
\* What stays pending without terminal proof: the fence admitted the request
\* and no terminal event will come. Nothing was stored (section 5.1 of the
\* review), or the object was stored and its event lost; no read tells the
\* first from a request still on its way.
CreateUnprovable == cOp = "admitted" /\ cAudit = "lost" /\ cReq \in {"crashed", "refused", "stored"}
CreateDecided == cOp = "open" ~> cOp \in {"admitted", "aborted", "done"}
CreateEnds == cOp = "admitted" ~> (cOp = "done" \/ CreateUnprovable)
CreateEndsWithoutException == cOp = "admitted" ~> cOp = "done"

-----------------------------------------------------------------------------
\* Part "issuance": a Certificate of the operator, the Secret cert-manager
\* issues for it, and the prune of that Secret (P0 2 and 3).
\*
\* The Certificate's name is held first by the operator's Certificate A, and
\* later possibly by B, another owner's Certificate under the same name.
\* Secrets under the Secret's name: S1 issued for A, S2 issued for B, SF
\* written by someone who sets the field manager cert-manager uses.

IInit ==
  /\ iCert = "none" /\ iSec = "none" /\ iRef = FALSE /\ iJ = "none"
  /\ iOp = "none" /\ iCm = "none" /\ iPrune = "idle" /\ iAbsent = FALSE
  /\ iVictim = FALSE

Issued(c) == IF c = "A" THEN "S1" ELSE "S2"

IBeginCreate ==
  /\ IOn
  /\ iOp = "none"
  /\ iOp' = "begun"
  /\ iJ' = IF GuardExpectAtBegin THEN "expected" ELSE iJ
  /\ UNCHANGED <<iCert, iSec, iRef, iCm, iPrune, iAbsent, iVictim>>

ICreateLands ==
  /\ IOn
  /\ iOp = "begun" /\ iCert = "none"
  /\ iOp' = "created" /\ iCert' = "A"
  /\ UNCHANGED <<iSec, iRef, iJ, iCm, iPrune, iAbsent, iVictim>>

\* Head code: the issuance is recorded after the CREATE, from the live
\* Certificate. A process that dies before never records it.
IExpect ==
  /\ IOn
  /\ iOp = "created" /\ iCert = "A"
  /\ iOp' = "expected"
  /\ iJ' = IF iJ = "none" THEN "expected" ELSE iJ
  /\ UNCHANGED <<iCert, iSec, iRef, iCm, iPrune, iAbsent, iVictim>>

\* cert-manager decides a write from the live Certificate; it lands later,
\* whether the Certificate is still there or not.
ICmDecide ==
  /\ IOn
  /\ iCert \in {"A", "B"} /\ iCm = "none"
  /\ iCm' = iCert
  /\ UNCHANGED <<iCert, iSec, iRef, iJ, iOp, iPrune, iAbsent, iVictim>>

ICmStore ==
  /\ IOn
  /\ iCm # "none"
  /\ iSec' = Issued(iCm) /\ iCm' = "none"
  /\ UNCHANGED <<iCert, iRef, iJ, iOp, iPrune, iAbsent, iVictim>>

IForge ==
  /\ IOn
  /\ iSec = "none"
  /\ iSec' = "SF"
  /\ UNCHANGED <<iCert, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

ICertGone ==
  /\ IOn
  /\ iCert \in {"A", "B"}
  /\ iCert' = IF iCert = "A" THEN "gone" ELSE "Bgone"
  /\ UNCHANGED <<iSec, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

IOtherOwnerCreates ==
  /\ IOn
  /\ iCert = "gone"
  /\ iCert' = "B"
  /\ UNCHANGED <<iSec, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

ISecretGone ==
  /\ IOn
  /\ iSec # "none"
  /\ iSec' = "none"
  /\ UNCHANGED <<iCert, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

\* The garbage collector, when cert-manager sets an owner reference on the
\* Secret (off by default).
IGarbageCollect ==
  /\ IOn
  /\ SecretOwnerReference
  /\ iSec \in {"S1", "S2"}
  /\ iCert \notin {"A", "B"}
  /\ iSec' = "none"
  /\ UNCHANGED <<iCert, iRef, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

IReference ==
  /\ IOn
  /\ iRef' = ~iRef
  /\ UNCHANGED <<iCert, iSec, iJ, iOp, iCm, iPrune, iAbsent, iVictim>>

\* The prune of the Secret, once A is no longer wanted: it reads the Secret and
\* decides, then deletes it conditional on its UID and resourceVersion (a new
\* reference elsewhere changes neither). GuardProvenance: the Secret was
\* written by an issuance, not by whoever sets the field manager.
\* GuardIssuanceIdentity: it was issued for A, and a bound issuance is never
\* moved to another Secret. Head code: any Secret with
\* cert-manager's field manager is accepted, a bound issuance is moved to the
\* Secret now there, and references are checked at the read only.
Acceptable(s) ==
  /\ GuardProvenance => s # "SF"
  /\ GuardIssuanceIdentity => s # "S2" /\ iJ \in {"expected", s}
  /\ iJ \in {"expected", "S1", "S2", "SF"}

IPruneRead ==
  /\ IOn
  /\ iPrune = "idle" /\ iOp \notin {"none", "begun"} /\ iCert # "A"
  /\ iSec # "none" /\ Acceptable(iSec) /\ ~iRef
  /\ iJ' = iSec
  /\ iPrune' = iSec
  /\ UNCHANGED <<iCert, iSec, iRef, iOp, iCm, iAbsent, iVictim>>

IPruneDelete ==
  /\ IOn
  /\ iPrune # "idle"
  /\ IF iSec = iPrune /\ (GuardReferenceSerialized => ~iRef)
       THEN /\ iSec' = "none"
            /\ iVictim' = (iVictim \/ iPrune # "S1" \/ iRef)
       ELSE UNCHANGED <<iSec, iVictim>>
  /\ iPrune' = "idle"
  /\ UNCHANGED <<iCert, iRef, iJ, iOp, iCm, iAbsent>>

\* The issuance is forgotten once the Certificate and the Secret are both gone
\* and its CREATE is no longer pending (an open CREATE keeps absence open).
\* Head code: cert-manager may still hold a write decided earlier.
IForget ==
  /\ IOn
  /\ iOp # "begun" /\ iJ # "none" /\ iCert # "A" /\ iSec = "none"
  /\ GuardDrainDerived => iCm = "none"
  /\ iJ' = "none"
  /\ UNCHANGED <<iCert, iSec, iRef, iOp, iCm, iPrune, iAbsent, iVictim>>

\* Absence is confirmed when the journal knows of no issuance and the operator's
\* Certificate is gone; a Secret without the operator's marks is not seen.
IConfirmAbsence ==
  /\ IOn
  /\ iOp \notin {"none", "begun"} /\ iCert # "A" /\ iJ = "none" /\ ~iAbsent
  /\ iAbsent' = TRUE
  /\ UNCHANGED <<iCert, iSec, iRef, iJ, iOp, iCm, iPrune, iVictim>>

INext ==
  \/ IBeginCreate \/ ICreateLands \/ IExpect \/ ICmDecide \/ ICmStore \/ IForge
  \/ ICertGone \/ IOtherOwnerCreates \/ ISecretGone \/ IGarbageCollect
  \/ IReference \/ IPruneRead \/ IPruneDelete \/ IForget \/ IConfirmAbsence

NoForeignSecretDeleted == ~iVictim
NoOrphanAfterAbsence == iAbsent => iSec # "S1"

-----------------------------------------------------------------------------
\* Part "protection": one object, its protection by two operator processes,
\* and a DELETE by the prune (P0 4 and 5). The object has a finalizer, so an
\* accepted DELETE leaves it terminating before it goes.

PInit ==
  /\ pObj = "live" /\ pDel = "none" /\ pKey = 0 /\ pNext = 0
  /\ pSnap = [p \in Procs |-> 0] /\ pBelief = [p \in Procs |-> 0]
  /\ pExternal = FALSE /\ pViolated = FALSE

PBeginDelete ==
  /\ POn
  /\ pDel = "none" /\ pObj = "live" /\ pKey = 0
  /\ pDel' = "inflight"
  /\ UNCHANGED <<pObj, pKey, pNext, pSnap, pBelief, pExternal, pViolated>>

\* The DELETE is accepted; the request ends and leaves the journal.
PDeleteLands ==
  /\ POn
  /\ pDel = "inflight"
  /\ pDel' = "ended"
  /\ pObj' = IF pObj = "live" THEN "terminating" ELSE pObj
  /\ UNCHANGED <<pKey, pNext, pSnap, pBelief, pExternal, pViolated>>

\* The finalizer is removed and the object goes.
PFinalize ==
  /\ POn
  /\ pObj = "terminating"
  /\ pObj' = "gone"
  /\ pViolated' = (pViolated \/ (~pExternal /\ \E p \in Procs : pBelief[p] # 0))
  /\ UNCHANGED <<pDel, pKey, pNext, pSnap, pBelief, pExternal>>

PExternalDelete ==
  /\ POn
  /\ pObj = "live"
  /\ pObj' = "terminating" /\ pExternal' = TRUE
  /\ UNCHANGED <<pDel, pKey, pNext, pSnap, pBelief, pViolated>>

\* Serve: refused while the DELETE is in flight. Head code: a DELETE already
\* accepted no longer counts. GuardServeLive: the object read again must be
\* live, without a deletion timestamp.
PServe(p) ==
  /\ POn
  /\ pNext < MaxInstallations /\ pKey = 0
  /\ pDel # "inflight"
  /\ GuardServeLive => pObj = "live"
  /\ pNext' = pNext + 1 /\ pKey' = pNext + 1
  /\ pBelief' = [pBelief EXCEPT ![p] = pNext + 1]
  /\ UNCHANGED <<pObj, pDel, pSnap, pExternal, pViolated>>

\* Retire, read then write. Head code: the write removes whatever installation
\* is there. GuardInstallation: only the installation it read.
PRetireRead(p) ==
  /\ POn
  /\ pKey # 0 /\ pSnap[p] = 0
  /\ pSnap' = [pSnap EXCEPT ![p] = pKey]
  /\ UNCHANGED <<pObj, pDel, pKey, pNext, pBelief, pExternal, pViolated>>

PRetire(p) ==
  /\ POn
  /\ pSnap[p] # 0
  /\ IF ~GuardInstallation \/ pKey = pSnap[p]
       THEN /\ pKey' = 0
            /\ pBelief' = [q \in Procs |-> IF pBelief[q] = pSnap[p] THEN 0 ELSE pBelief[q]]
       ELSE UNCHANGED <<pKey, pBelief>>
  /\ pSnap' = [pSnap EXCEPT ![p] = 0]
  /\ UNCHANGED <<pObj, pDel, pNext, pExternal, pViolated>>

PNext ==
  \/ PBeginDelete \/ PDeleteLands \/ PFinalize \/ PExternalDelete
  \/ \E p \in Procs : PServe(p) \/ PRetireRead(p) \/ PRetire(p)

\* No object a process relies on is deleted by the operator, in any order.
ProtectedNeverDeleted == ~pViolated

-----------------------------------------------------------------------------
\* Part "scale": the writers of /scale of workload A, and two operator
\* processes handing it over (P0 6 and 7). U is the HPA in place; K (a KEDA
\* ScaledObject, with the HPA KEDA derives) and H (an HPA) are the writers the
\* two processes introduce. Another writer can point U at workload B.

Writers == {"U", "K", "H"}
Introduces == [P1 |-> "K", P2 |-> "H"]

SInit ==
  /\ sTarget = [w \in Writers |-> IF w = "U" THEN "A" ELSE "none"]
  /\ sStep = [p \in Procs |-> "idle"]
  /\ sResv = "none" /\ sForeign = FALSE

\* Preflight: no writer of A is being introduced (pending CREATE), and U
\* scales A. GuardReservation: the handoff also takes the reservation of A in
\* the same journal update.
SPreflight(p) ==
  /\ SOn
  /\ sStep[p] = "idle"
  /\ sTarget["U"] = "A"
  /\ \A q \in Procs : sStep[q] # "retired"
  /\ GuardReservation => sResv = "none"
  /\ sResv' = IF GuardReservation THEN p ELSE sResv
  /\ sStep' = [sStep EXCEPT ![p] = "checked"]
  /\ UNCHANGED <<sTarget, sForeign>>

SRetarget ==
  /\ SOn
  /\ sTarget["U"] = "A"
  /\ sTarget' = [sTarget EXCEPT !["U"] = "B"]
  /\ UNCHANGED <<sStep, sResv, sForeign>>

\* Retire U: read it, DELETE conditional on that read's resourceVersion. Head
\* code: the read does not check the target again. GuardTargetOnDeleteRead:
\* it does, and the handoff stops when U no longer scales A.
SRetire(p) ==
  /\ SOn
  /\ sStep[p] = "checked"
  /\ IF sTarget["U"] = "none"
       THEN UNCHANGED <<sTarget, sForeign>>
       ELSE IF GuardTargetOnDeleteRead /\ sTarget["U"] # "A"
         THEN UNCHANGED <<sTarget, sForeign>>
         ELSE /\ sTarget' = [sTarget EXCEPT !["U"] = "none"]
              /\ sForeign' = (sForeign \/ sTarget["U"] # "A")
  /\ sStep' = [sStep EXCEPT ![p] = IF GuardTargetOnDeleteRead /\ sTarget["U"] \notin {"A", "none"}
                                     THEN "done" ELSE "retired"]
  /\ UNCHANGED sResv

SCreate(p) ==
  /\ SOn
  /\ sStep[p] = "retired"
  /\ sTarget' = [sTarget EXCEPT ![Introduces[p]] = "A"]
  /\ sStep' = [sStep EXCEPT ![p] = "done"]
  /\ sResv' = IF sResv = p THEN "none" ELSE sResv
  /\ UNCHANGED sForeign

SNext ==
  \/ SRetarget
  \/ \E p \in Procs : SPreflight(p) \/ SRetire(p) \/ SCreate(p)

SingleScaleWriter == Cardinality({w \in Writers : sTarget[w] = "A"}) <= 1
NoForeignAutoscalerDeleted == ~sForeign

-----------------------------------------------------------------------------
\* Part "canary": the recovery of a lost weighted object (P0 8). The canary
\* steps are 1 (20 percent) and 2 (50 percent); step 1 is the last step the
\* operator verified. Argo writes the weights of a step before its status.

Weight(s) == IF s = 1 THEN "w20" ELSE "w50"

KInit ==
  /\ kStep = 1 /\ kStatus = 1 /\ kObject = "w20" /\ kPaused = FALSE
  /\ kRec = "idle" /\ kSafe = 1 /\ kFinal = 0

KArgoAdvance ==
  /\ KOn
  /\ ~kPaused /\ kStep = 1 /\ kRec = "idle" /\ kObject # "none"
  /\ kStep' = 2
  /\ kObject' = Weight(2)
  /\ UNCHANGED <<kStatus, kPaused, kRec, kSafe, kFinal>>

KArgoStatus ==
  /\ KOn
  /\ kStatus # kStep
  /\ kStatus' = kStep
  /\ UNCHANGED <<kStep, kObject, kPaused, kRec, kSafe, kFinal>>

\* Argo writes the weights of its step into a recreated object once unpaused.
KArgoReconcile ==
  /\ KOn
  /\ ~kPaused /\ kObject = "w0"
  /\ kObject' = Weight(kStep)
  /\ UNCHANGED <<kStep, kStatus, kPaused, kRec, kSafe, kFinal>>

KLose ==
  /\ KOn
  /\ kObject # "none" /\ kRec = "idle"
  /\ kObject' = "none"
  /\ UNCHANGED <<kStep, kStatus, kPaused, kRec, kSafe, kFinal>>

KStart ==
  /\ KOn
  /\ kRec = "idle" /\ kObject = "none"
  /\ kPaused' = TRUE /\ kRec' = "started"
  /\ UNCHANGED <<kStep, kStatus, kObject, kSafe, kFinal>>

KRecreate ==
  /\ KOn
  /\ kRec = "started"
  /\ kObject' = "w0" /\ kRec' = "recreated"
  /\ UNCHANGED <<kStep, kStatus, kPaused, kSafe, kFinal>>

KResume ==
  /\ KOn
  /\ kRec = "recreated"
  /\ kPaused' = FALSE /\ kRec' = "resumed"
  /\ UNCHANGED <<kStep, kStatus, kObject, kSafe, kFinal>>

\* StepReturned. Head code: any step at or past the safe one ends the
\* recovery. GuardExactSafeStep: only the safe step itself; otherwise the
\* recovery stays open with its diagnosis.
KReturned ==
  /\ KOn
  /\ kRec = "resumed" /\ kObject \in {"w20", "w50"}
  /\ LET s == IF kObject = "w20" THEN 1 ELSE 2 IN
       /\ IF GuardExactSafeStep THEN s = kSafe ELSE s >= kSafe
       /\ kFinal' = s
  /\ kRec' = "returned"
  /\ UNCHANGED <<kStep, kStatus, kObject, kPaused, kSafe>>

KNext ==
  \/ KArgoAdvance \/ KArgoStatus \/ KArgoReconcile \/ KLose
  \/ KStart \/ KRecreate \/ KResume \/ KReturned

ReturnsToSafeStep == kRec = "returned" => kFinal = kSafe

-----------------------------------------------------------------------------
\* Part "pause": the recovery lifting its own pause of a Rollout while another
\* actor may pause it too (P0 9). A pause is one boolean; every write changes
\* the resourceVersion.

QInit == qPaused = TRUE /\ qOther = FALSE /\ qRV = 0 /\ qRec = "idle" /\ qSnap = 0

QCheck ==
  /\ QOn
  /\ qRec = "idle"
  /\ qRec' = IF qOther THEN "kept" ELSE "checked"
  /\ qSnap' = qRV
  /\ UNCHANGED <<qPaused, qOther, qRV>>

\* Head code: the PATCH reads the Rollout again and writes on that read's
\* resourceVersion, without checking the holders again. GuardPauseSameRead:
\* the PATCH is conditional on the read that checked them; on a conflict the
\* recovery checks again.
QUnpause ==
  /\ QOn
  /\ qRec = "checked"
  /\ IF GuardPauseSameRead /\ qRV # qSnap
       THEN /\ qRec' = "idle" /\ UNCHANGED <<qPaused, qRV>>
       ELSE /\ qPaused' = FALSE /\ qRec' = "done" /\ qRV' = qRV + 1
  /\ UNCHANGED <<qOther, qSnap>>

QOtherPause ==
  /\ QOn
  /\ ~qOther /\ qRV < MaxWrites
  /\ qOther' = TRUE /\ qPaused' = TRUE /\ qRV' = qRV + 1
  /\ UNCHANGED <<qRec, qSnap>>

QOtherUnpause ==
  /\ QOn
  /\ qOther /\ qRV < MaxWrites
  /\ qOther' = FALSE /\ qPaused' = FALSE /\ qRV' = qRV + 1
  /\ UNCHANGED <<qRec, qSnap>>

QNext == QCheck \/ QUnpause \/ QOtherPause \/ QOtherUnpause

NeverLiftsAnotherPause == qOther => qPaused

-----------------------------------------------------------------------------
\* Part "port": a change of the served path under one key, A to B in revision
\* 1, then B to C in revision 2, by a process that can crash at any step
\* (P0 10). The journal keeps the step reached under the key.

ChangeOf(r) == IF r = 1 THEN "AB" ELSE "BC"
To(r) == IF r = 1 THEN "B" ELSE "C"

TInit ==
  /\ tRoute = "A" /\ tBackends = {"A"} /\ tRev = 1 /\ tPc = "start"
  /\ tSt = "none" /\ tChange = "none" /\ tCut = FALSE

\* Head code: the step stored under the key is taken as this change's.
\* GuardPathKey: only when it was reached for this revision's change.
TStart ==
  /\ TOn
  /\ tPc = "start"
  /\ LET eff == IF GuardPathKey /\ tChange # ChangeOf(tRev) THEN "none" ELSE tSt IN
       tPc' = CASE eff = "none" -> "prepare"
                [] eff = "promoted" -> "promoted"
                [] OTHER -> "routed"
  /\ UNCHANGED <<tRoute, tBackends, tRev, tSt, tChange, tCut>>

TPrepare ==
  /\ TOn
  /\ tPc = "prepare"
  /\ tBackends' = tBackends \cup {To(tRev)} /\ tPc' = "prepared"
  /\ UNCHANGED <<tRoute, tRev, tSt, tChange, tCut>>

TPromote ==
  /\ TOn
  /\ tPc = "prepared"
  /\ tSt' = "promoted" /\ tChange' = ChangeOf(tRev) /\ tPc' = "promoted"
  /\ UNCHANGED <<tRoute, tBackends, tRev, tCut>>

TRoute ==
  /\ TOn
  /\ tPc = "promoted"
  /\ tRoute' = To(tRev) /\ tSt' = "routed" /\ tPc' = "routed"
  /\ UNCHANGED <<tBackends, tRev, tChange, tCut>>

TPrune ==
  /\ TOn
  /\ tPc = "routed"
  /\ tCut' = (tCut \/ tRoute \notin {To(tRev)})
  /\ tBackends' = {To(tRev)}
  /\ tSt' = "none" /\ tChange' = "none" /\ tPc' = "done"
  /\ UNCHANGED <<tRoute, tRev>>

TCrash ==
  /\ TOn
  /\ tPc \notin {"start", "done"}
  /\ tPc' = "start"
  /\ UNCHANGED <<tRoute, tBackends, tRev, tSt, tChange, tCut>>

TNextRevision ==
  /\ TOn
  /\ tRev = 1 /\ tPc = "start"
  /\ tRev' = 2
  /\ UNCHANGED <<tRoute, tBackends, tPc, tSt, tChange, tCut>>

TNextRev2 ==
  /\ TOn
  /\ tRev = 1 /\ tPc = "done"
  /\ tRev' = 2 /\ tPc' = "start"
  /\ UNCHANGED <<tRoute, tBackends, tSt, tChange, tCut>>

TNext ==
  \/ TStart \/ TPrepare \/ TPromote \/ TRoute \/ TPrune \/ TCrash
  \/ TNextRevision \/ TNextRev2

ServedPathKept == ~tCut

-----------------------------------------------------------------------------

vars == <<createVars, issuanceVars, protectionVars, scaleVars, canaryVars, pauseVars, portVars>>

Init == CInit /\ IInit /\ PInit /\ SInit /\ KInit /\ QInit /\ TInit

Next == CNext \/ INext \/ PNext \/ SNext \/ KNext \/ QNext \/ TNext

\* Progress of a CREATE under weak fairness: the old leader may die and the
\* environment may lose an answer or an event, but the webhook, the API server
\* and the recovering process keep taking their steps.
CreateFair ==
  /\ WF_createVars(CAdmit \/ CDeny \/ CAdmitAnswerLost)
  /\ WF_createVars(CPersist \/ CRefuse \/ CCrash)
  /\ WF_createVars(RRead)
  /\ WF_createVars(RDecide)

Spec == Init /\ [][Next]_vars
FairSpec == Spec /\ CreateFair

\* The properties the review asked for, together.
NoDeleteOfProtectedOrForeign == ProtectedNeverDeleted /\ NoForeignSecretDeleted /\ NoForeignAutoscalerDeleted
NoOrphanAfterConvergence == NoOrphanCreate /\ NoOrphanAfterAbsence /\ NeverStoredAfterAbort
=============================================================================
