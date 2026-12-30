"""Writes the TLC configurations of ApplyDesign.tla.

Each scenario enables the mechanisms one interaction needs. Each mutant turns
one guard off and names the property it must violate; each witness runs the
monitor of one interleaving of section 11.3. Run it after changing a
scenario, a guard or a property, and commit the configurations it writes.
"""
import os
OUT = os.path.dirname(os.path.abspath(__file__))
GUARDS = """GActivationIntent GCertCurrent GBarrierCAS GEvidenceSameAttempt GReadAfterStore GUpdateProof
GResolveCAS GDrainPending GNo5xxProof GVerifyAbsence GExclusiveNamespace GExclusiveIssuer GNoIssuanceInFlight
GSingleChain GChainTarget GCanonicalChain GScaleOrder GPauseDrain
GResumeExact GAnalysisCurrent GPublishBeforeAdvance GInvalidateOnLoss GSingleWeightWriter GIndependentPause
GQueuePause GStableRoute GBackendReady GDrainInflight GDrainInstalled GAdmitLiveOwner GFreshIdentity
GAnalysisBarrier GRecoverInitial GResultBound GCreatePaused GStableAfterActive GCanaryOnlyWeights GContentProtect GRewriteFirst GStaleRouteFirst GConfirmedRewrite
GProtectedCheck GDecisionVersion GScaleObserved GPreserveBoth GRequery GRestoreWorker GRestore GRequeryOutcome GAbandonAfterRestore GConfirmDeferred GCertifyDeferred GReportHeld GConfirmRefused GRecheckDeferred
GScaleAdmit GAttemptRV GDeleteAdmit GDeleteCollection GLastFinalizer GScaleBounds GNoWriterExemption
GRenameBack GRecoverHeld
GRouteAfterTable GMinAfterRoute GDropAfterRoute GNoHttpScaledObject GWakeFirst GFenceFresh GStatusFenced
GAdmissionAnswer GAdmissionShape GTombstone""".split()
SAFETY = """TypeOK NoForeignMutation NoResurrection NoStaleMutation NoFalseDeletion RetirementIsMonotonic
NoLiveChildDeleted SingleScaleChain InterceptorRoutesItsHosts ScaleCapacity ScaleTransitionSafe StablePathAvailable NoTrafficCut
WeightsFollowCertification StableRouteServesActivated WeightsOnlyInCanary CompensationRestoresContent ActiveContentKept KnownIsTheTerminal NoAbandonedActivation ConfirmedServesItsOwn CertifiedIsConfirmable HeldIsNeverConfirmed""".split()
ACTION = "NoLateEffect NoLateDependent ExactSafeStepRecovery NoAdvanceBeforeRecert CertifiedIsCurrent PauseKept PauseRequestKept PauseAfterPromotion ActivationSound HeldStaysReported NoConfirmWhileHeld".split()

SCEN = {
 # name: (mechanisms, NRev, NSteps, MaxLosses, NAttempts, Feasible, AssumeEvidence)
 'activation':        (["revisions", "promote", "held", "heldlate"], 3, 1, 0, 1, True, True),
 'activation-deep':   (["revisions", "promote", "worker", "canary", "loss", "deadline", "held", "heldlate"], 3, 1, 1, 1, True, True),
 'compensation':      (["revisions", "promote", "worker", "deadline"], 2, 1, 0, 1, True, True),
 # A held object is deferred only on the worker root the candidate shares with the confirmed
 # revision: revision 3 shares revision 2's, so the held scenarios take three revisions.
 # The three held scenarios below take 3 to 6 million distinct states and 5 to 7 minutes on
 # 5 workers, too close to the 10 minutes of a quick configuration in CI: they run deep. The
 # quick profile keeps the held object in activation and progress-held.
 'compensation-held-deep': (["revisions", "promote", "worker", "deadline", "held", "heldlate"], 3, 1, 0, 1, True, True),
 # The certification as a status write through the barrier, with a held object.
 'status-held-deep':  (["revisions", "promote", "leaders", "status", "held", "heldlate"], 3, 1, 0, 1, True, True),
 # Revisions 3 and 4 both share revision 2's worker root: a held candidate is superseded.
 'held-supersede-deep': (["revisions", "promote", "held", "heldlate"], 4, 1, 0, 1, True, True),
 'compensation-deep': (["revisions", "promote", "worker", "leaders", "deadline"], 3, 1, 0, 1, True, True),
 'traffic':           (["revisions", "promote", "traffic", "routers"], 2, 1, 0, 1, True, True),
 'traffic-deep':      (["revisions", "promote", "traffic", "routers"], 3, 1, 0, 1, True, True),
 # The stable route moves through a new routes root, whose IngressRoute the cell writes
 # beside the replaced one; a router that holds both serves the old one (#1719).
 'reroute':           (["revisions", "promote", "traffic", "routers", "reroute"], 2, 1, 0, 1, True, True),
 # A candidate that reuses roots of the confirmed revision and fails: the cell writes them
 # again from the confirmed revision's content after it gives the candidate up.
 'progress-compensate-reuse': (["revisions", "promote", "worker"], 3, 1, 0, 1, True, True),
 # The same, for the positive check: it explores the whole graph, past the five minutes of
 # the quick profile, while the negative control stops at its counterexample in about one.
 'progress-compensate-reuse-deep': (["revisions", "promote", "worker"], 3, 1, 0, 1, True, True),
 'progress-reroute':  (["revisions", "promote", "routers", "reroute"], 2, 1, 0, 1, True, True),
 # The same with a compensation (the candidate's worker fails, the core ends the operation)
 # and with three revisions, where C reuses A's server and B's worker: (a) and (b) together.
 'reroute-compensation': (["revisions", "promote", "worker", "deadline", "routers", "reroute"], 2, 1, 0, 1, True, True),
 'reroute-reuse':     (["revisions", "promote", "routers", "reroute"], 3, 1, 0, 1, True, True),
 'progress-reroute-reuse-deep': (["revisions", "promote", "routers", "reroute"], 3, 1, 0, 1, True, True),
 'barrier':           (["b9", "deletion"], 2, 1, 0, 2, True, True),
 'barrier-deep':      (["b9", "deletion", "leaders", "promote"], 2, 1, 0, 2, True, True),
 'backend':           (["b9", "promote"], 2, 1, 0, 1, True, True),
 # The weights of a canary are the one route to a backend before ACTIVE, so the readiness
 # guard lives in StartCanary and its mutant needs the canary.
 'backend-canary':    (["b9", "promote", "canary"], 2, 1, 0, 1, True, True),
 'update':            (["update", "deletion", "leaders"], 1, 1, 0, 2, True, True),
 'handoff':           (["update", "handoff", "deletion", "leaders"], 1, 1, 0, 2, True, True),
 'handoff-deep':      (["update", "handoff", "deletion", "leaders"], 1, 1, 0, 2, True, True),
 'progress-handoff':  (["update", "handoff", "leaders"], 1, 1, 0, 2, True, True),
 'issuance':          (["issuance", "promote"], 2, 1, 0, 1, True, True),
 'issuance-deletion': (["issuance", "deletion"], 2, 1, 0, 1, True, True),
 'issuance-deep':     (["issuance", "deletion", "b9", "promote"], 2, 1, 0, 2, True, True),
 'scale':             (["scale", "pause", "traffic", "routers", "opwrite"], 1, 1, 0, 1, True, True),
 # The same scenario with four steps of the scale chain instead of three: with the routers
 # that install the route on their own and the requests that carry their path, it takes
 # 14.7 million distinct states and 3 h 45 min on 2 workers, far past the 10 minutes a
 # quick configuration gets in CI, so it runs in the deep profile. At three steps the quick
 # one takes 1.4 million distinct states and 74 s in CI.
 'scale-deep':        (["scale", "pause", "traffic", "routers", "opwrite"], 1, 1, 0, 1, True, True),
 'canary':            (["promote", "canary", "loss", "analysis"], 2, 2, 2, 1, True, True),
 'canary-deep':       (["promote", "canary", "loss", "analysis", "routers"], 2, 3, 2, 1, True, True),
 'leaders':           (["revisions", "promote", "leaders"], 2, 1, 0, 1, True, True),
 # The certification as the operator's status write through the barrier, with a
 # second leader: a write of the first one stored after the takeover.
 'status':            (["revisions", "promote", "leaders", "status"], 2, 1, 0, 1, True, True),
 'pause':             (["promote", "canary", "pause", "loss"], 2, 1, 1, 1, True, True),
 'recovery':          (["revisions", "promote", "canary", "loss"], 3, 1, 1, 1, True, True),
 'progress':          (["promote", "worker", "deadline"], 2, 1, 0, 1, True, True),
 # The same without the core's failure decision: a certification whose answer was lost
 # leaves a compensated cell waiting on an operation nothing ends.
 'progress-nodeadline': (["promote", "worker"], 2, 1, 0, 1, True, True),
 'progress-clean':    (["revisions", "promote"], 3, 1, 0, 1, True, True),
 # The same with an owner that holds an object the candidate defers on a root it reuses:
 # revision 3 reuses revision 2's worker root, so it takes three revisions.
 'progress-held':     (["revisions", "promote", "held", "heldlate"], 3, 1, 0, 1, True, True),
 'progress-held-deadline': (["revisions", "promote", "held", "deadline"], 3, 1, 0, 1, True, True),
 'scale-two':         (["scale"], 2, 1, 0, 1, True, True),
 'progress-deletion': (["b9", "deletion"], 2, 1, 0, 1, True, True),
 'progress-canary':   (["promote", "canary", "loss", "analysis"], 2, 2, 2, 1, True, True),
 'progress-issuance-deep': (["promote", "issuance"], 2, 1, 0, 1, True, True),
 'analysis-deletion': (["promote", "canary", "analysis", "deletion"], 2, 1, 0, 1, True, True),
 'scale-pause-two':   (["scale", "pause", "opwrite"], 2, 1, 0, 1, True, True),
 'scale-objects':     (["scale", "pause", "objects", "opwrite"], 1, 1, 0, 1, True, True),
 'scale-objects-deep': (["scale", "pause", "objects", "opwrite", "alternate"], 1, 1, 0, 1, True, True),
 # HTTP at zero with the route alternating between the interceptor and the Service,
 # against the pause and the operator's writes: 1.26 million states, 114s on 3 CPUs.
 # The objects mechanism joins them in scale-objects-deep.
 'scale-alternate':   (["scale", "pause", "opwrite", "alternate"], 1, 1, 0, 1, True, True),
 'scale-objects-three': (["scale", "pause", "objects", "opwrite"], 1, 1, 0, 1, True, True),
 # The alternation with requests in flight on two routers that install the route
 # on their own: the capacity invariants then speak about real requests.
 'scale-alternate-traffic': (["scale", "alternate", "traffic", "routers"], 1, 1, 0, 1, True, True),
}

# A Deployment deleted from outside the operator takes its capacity with it:
# the scenarios that delete one check the pause, not the capacity.
OUTSIDE_DELETION = {'scale-objects', 'scale-objects-deep', 'scale-objects-three'}
CAPACITY = {'ScaleCapacity', 'StablePathAvailable', 'NoTrafficCut'}

CHECKS = []

# Refusals and crashes of the requests of a handoff, and writes of another
# writer between them: one in the quick safety scenario and two in the deep
# one (handoff-deep, past the 20 minute limit of the quick profile), and one
# where the progress property is checked (a progress configuration has no
# view, so each retry would add states without bound).
OP_FAILURES = {'handoff': 1, 'handoff-deep': 2, 'progress-handoff': 1}

def cfg(name, scen, off=(), invs=None, props=None, spec='Spec', witness=0, feasible=None, evidence=None,
        comment='', expect='pass', constraint=None, deep=False):
    mech, nrev, nsteps, ml, na, fe, ev = SCEN[scen]
    # scale-objects takes two steps of the scale chain in the quick profile and
    # three in the deep one. The deletion mutants violate with two; the
    # operator's exemption from the bounds needs three, and its mutant finds
    # the violation in seconds (scale-objects-three).
    sb = {'scale-two': 1, 'scale-pause-two': 2, 'scale-objects': 2, 'scale-objects-deep': 3, 'scale-alternate': 4, 'scale-alternate-traffic': 4,
          'scale-objects-three': 3, 'scale': 3, 'scale-deep': 4}.get(scen, 4)
    if feasible is not None: fe = feasible
    if evidence is not None: ev = evidence
    L = ['\\* ' + l for l in comment.strip().split('\n')] + ['CONSTANTS',
         f'  NRev = {nrev}', f'  NSteps = {nsteps}', f'  MaxLosses = {ml}', f'  MaxOpFailures = {OP_FAILURES.get(scen, 0)}', f'  NAttempts = {na}', f'  ScaleBudget = {sb}',
         '  Mechanisms = {' + ', '.join(f'"{m}"' for m in mech) + '}',
         f'  Feasible = {"TRUE" if fe else "FALSE"}', f'  AssumeEvidence = {"TRUE" if ev else "FALSE"}',
         f'  Witness = {witness}']
    L += [f'  {g} = {"FALSE" if g in off else "TRUE"}' for g in GUARDS]
    L.append(f'SPECIFICATION {spec}')
    if spec == 'Spec': L.append('VIEW View')
    if invs: L.append('INVARIANTS ' + ' '.join(invs))
    if props: L.append('PROPERTIES ' + ' '.join(props))
    if constraint: L.append('ACTION_CONSTRAINT ' + constraint)
    L.append('CHECK_DEADLOCK FALSE')
    open(os.path.join(OUT, f'apply-design-{name}.cfg'), 'w').write('\n'.join(L) + '\n')
    CHECKS.append((name, 'deep' if deep or scen.endswith('-deep') else 'quick', expect))


# Mutants: guard off -> (scenario, kind, name). kind inv = invariant, prop = property.
MUTANTS = [
 ('GActivationIntent', 'activation', 'prop', 'ActivationSound', 'activation of a stale revision'),
 ('GCertCurrent', 'activation', 'prop', 'ActivationSound', 'activation on a certification of an older request'),
 ('GBarrierCAS', 'barrier', 'inv', 'NoResurrection', 'admission on a phase read before closing'),
 ('GEvidenceSameAttempt', 'barrier', 'inv', 'NoResurrection', 'evidence of another attempt ends a pending one'),
 ('GReadAfterStore', 'barrier', 'inv', 'NoResurrection', 'absence read before the storage ends a creation'),
 ('GUpdateProof', 'update', 'inv', 'NoStaleMutation', 'a preexisting UID taken as proof of an update'),
 ('GResolveCAS', 'barrier', 'inv', 'NoResurrection', 'conclusion written without a conditional update'),
 ('GDrainPending', 'barrier', 'inv', 'NoFalseDeletion', 'Deleted with a pending admission'),
 ('GNo5xxProof', 'barrier', 'inv', 'NoResurrection', 'a 5xx taken as proof'),
 ('GAdmissionShape', 'barrier', 'inv', 'NoResurrection', 'a 5xx known by its code, the 504 of a handler still running among them, taken as an admission refusal'),
 ('GVerifyAbsence', 'barrier', 'inv', 'NoFalseDeletion', 'finalization after a partial listing'),
 ('GExclusiveNamespace', 'barrier', 'inv', 'NoForeignMutation', 'namespace shared with another owner'),
 ('GExclusiveIssuer', 'issuance', 'inv', 'NoForeignMutation', 'one Secret for two Certificates'),
 ('GNoIssuanceInFlight', 'issuance', 'prop', 'NoLateDependent', 'retirement with an issuance in flight'),
 ('GSingleChain', 'scale', 'inv', 'SingleScaleChain', 'a second chain on one workload'),
 ('GChainTarget', 'scale-two', 'inv', 'SingleScaleChain', 'autoscaler target redirected'),
 ('GCanonicalChain', 'scale', 'inv', 'SingleScaleChain', 'mode change without the canonical controller'),
 ('GScaleOrder', 'scale', 'inv', 'ScaleCapacity', 'floor raised before the capacity is there'),
 ('GRouteAfterTable', 'scale', 'inv', 'InterceptorRoutesItsHosts', 'route moved to the interceptor before it routes the host'),
 ('GMinAfterRoute', 'scale', 'inv', 'ScaleCapacity', 'minimum dropped to zero while the route is on the Service'),
 ('GDropAfterRoute', 'scale', 'inv', 'InterceptorRoutesItsHosts', 'InterceptorRoute removed while the route is on the interceptor'),
 ('GNoHttpScaledObject', 'scale', 'inv', 'SingleScaleChain', 'an HTTPScaledObject makes the add-on create a ScaledObject of its own'),
 ('GWakeFirst', 'scale-alternate', 'inv', 'ScaleCapacity', 'route back on the Service with the minimum still 0'),
 ('GFenceFresh', 'scale-alternate', 'inv', 'ScaleCapacity', 'route written on a fence taken before a Doze'),
 ('GScaleObserved', 'scale', 'inv', 'ScaleCapacity', 'floor raised without the conditional write that ends older attempts'),
 ('GScaleBounds', 'scale', 'inv', 'ScaleCapacity', 'the admission checks the pause and not the minimum of the ScaledObject'),
 ('GNoWriterExemption', 'scale-pause-two', 'inv', 'ScaleTransitionSafe', 'the operator writes the replicas outside the bounds'),
 ('GNoWriterExemption', 'scale', 'inv', 'ScaleTransitionSafe', 'the operator writes the replicas outside the bounds', 'scale'),
 ('GNoWriterExemption', 'scale-objects-three', 'inv', 'ScaleTransitionSafe', 'the operator writes the replicas outside the bounds', 'objects'),
 ('GPauseDrain', 'scale', 'inv', 'ScaleTransitionSafe', 'pause certified without the conditional write on the zero it read'),
 ('GScaleAdmit', 'scale', 'inv', 'ScaleTransitionSafe', 'an autoscaler write off the paused count admitted during the pause'),
 ('GAttemptRV', 'scale', 'inv', 'ScaleTransitionSafe', 'a write stored without the resourceVersion its attempt carries'),
 ('GDeleteAdmit', 'scale-objects', 'inv', 'ScaleTransitionSafe', 'the deletion of a paused Deployment by name admitted'),
 ('GDeleteCollection', 'scale-objects', 'inv', 'ScaleTransitionSafe', 'the deletion of a paused Deployment by collection admitted'),
 ('GLastFinalizer', 'scale-objects', 'inv', 'ScaleTransitionSafe', 'the removal of the last finalizer of a paused Deployment admitted'),
 ('GQueuePause', 'pause', 'prop', 'PauseAfterPromotion', 'pause applied during a promotion'),
 ('GIndependentPause', 'pause', 'prop', 'PauseRequestKept', 'recovery consumes the pause'),
 ('GResumeExact', 'canary', 'prop', 'ExactSafeStepRecovery', 'resume without exact equality'),
 ('GAnalysisCurrent', 'canary', 'prop', 'CertifiedIsCurrent', 'old AnalysisRun certifies a step'),
 ('GPublishBeforeAdvance', 'canary', 'prop', 'NoAdvanceBeforeRecert', 'advance without publication of the certified step'),
 ('GInvalidateOnLoss', 'canary', 'prop', 'CertifiedIsCurrent', 'evidence of the lost object survives'),
 ('GSingleWeightWriter', 'canary', 'inv', 'WeightsFollowCertification', 'a second writer of the weights'),
 ('GStableRoute', 'canary', 'inv', 'StablePathAvailable', 'stable route missing during the canary'),
 ('GBackendReady', 'backend-canary', 'inv', 'StablePathAvailable', 'a canary weighs traffic to a backend that is not ready'),
 ('GDrainInflight', 'traffic', 'inv', 'NoTrafficCut', 'retirement with a request in flight'),
 ('GDrainInstalled', 'compensation', 'inv', 'NoLiveChildDeleted', 'retirement before the routers install the roll forward'),
 ('GAdmitLiveOwner', 'issuance', 'prop', 'NoLateDependent', 'a dependent admitted for a retiring owner'),
 ('GAnalysisBarrier', 'analysis-deletion', 'prop', 'NoLateEffect', 'AnalysisRun created outside the barrier'),
 ('GCreatePaused', 'scale-pause-two', 'inv', 'ScaleTransitionSafe', 'root created with replicas during a certified pause'),
 ('GFreshIdentity', 'activation', 'inv', 'RetirementIsMonotonic', 'reuse of a retiring root'),
 ('GRewriteFirst', 'activation', 'inv', 'NoLiveChildDeleted', 'retirement before the confirmed revision wrote again the roots it reuses'),
 ('GProtectedCheck', 'traffic', 'inv', 'NoLiveChildDeleted', 'retirement of a protected root'),
 ('GProtectedCheck', 'traffic', 'inv', 'ActiveContentKept', 'retirement of a protected root', 'activecontent'),
 ('GDecisionVersion', 'activation', 'inv', 'RetirementIsMonotonic', 'retirement written on a stale read'),
 ('GPreserveBoth', 'compensation', 'inv', 'NoLiveChildDeleted', 'candidate dropped before the answer'),
 ('GRequery', 'compensation', 'inv', 'NoLiveChildDeleted', 'lost answer taken as a rejection'),
 ('GRequeryOutcome', 'compensation', 'inv', 'NoAbandonedActivation', 'the ACTIVE pointer read as the end of an operation still in flight'),
 ('GRestoreWorker', 'compensation', 'inv', 'CompensationRestoresContent', 'compensation leaves the candidate worker'),
 ('GAbandonAfterRestore', 'compensation', 'inv', 'CompensationRestoresContent', 'candidate abandoned before the restore'),
 ('GConfirmDeferred', 'activation', 'inv', 'ConfirmedServesItsOwn', 'confirmation before the deferred write'),
 ('GCertifyDeferred', 'activation', 'inv', 'CertifiedIsConfirmable', 'certification ignores a deferred conflict'),
 ('GCertifyDeferred', 'activation', 'inv', 'HeldIsNeverConfirmed', 'certification ignores a deferred conflict', 'held'),
 ('GCertifyDeferred', 'status-held-deep', 'inv', 'HeldIsNeverConfirmed', 'the status write certifies over a deferred conflict', 'status'),
 ('GCertifyDeferred', 'activation', 'prop', 'HeldStaysReported', 'the certification clears a reported deferred conflict', 'stays'),
 ('GRecheckDeferred', 'activation', 'inv', 'HeldIsNeverConfirmed', 'a recertification skips the dry run'),
 ('GConfirmRefused', 'activation', 'prop', 'NoConfirmWhileHeld', 'the confirmation goes over an object taken after the certification'),
 ('GStableAfterActive', 'activation', 'inv', 'StableRouteServesActivated', 'the stable route moves to the candidate before the core activates it'),
 ('GStableAfterActive', 'canary', 'inv', 'StableRouteServesActivated', "the canary's stable route moves to the candidate before the core activates it", 'canary'),
 ('GCanaryOnlyWeights', 'activation', 'inv', 'WeightsOnlyInCanary', 'a promotion outside a canary weighs traffic to the candidate'),
 ('GStatusFenced', 'status', 'inv', 'NoStaleMutation', 'the status write passes the fence without staying pending'),
]
WITNESSES = {1: 'barrier', 2: 'barrier', 3: 'issuance-deletion', 4: 'activation', 5: 'leaders', 6: 'scale',
             7: 'canary', 8: 'traffic', 9: 'compensation', 10: 'recovery'}

def emit_all():
    for s in SCEN:
        # scale-objects-three only widens one mutant; its safety is scale-objects-deep.
        if not s.startswith('progress') and s != 'scale-objects-three':
            invs = SAFETY
            if s in OUTSIDE_DELETION:
                invs = [i for i in SAFETY if i not in CAPACITY]
            cfg(f'{s}-safety', s, invs=invs, props=ACTION,
                comment=f'Every guarantee on, scenario {s}: the safety properties hold.')
    for g, s, k, p, why, *suffix in MUTANTS:
        # A mutant turns one guard off, or the guards of one mechanism, the first naming it.
        off = g if isinstance(g, tuple) else (g,)
        cfg(f'mutant-{off[0][1:].lower()}' + ''.join('-' + x for x in suffix), s, off=off, invs=[p] if k == 'inv' else None,
            props=[p] if k == 'prop' else None,
            comment=f'Mutant: {why} ({" and ".join(off)} = FALSE). Must violate {p}.',
            expect=('invariant:' if k == 'inv' else 'property:') + p)
    # A witness searches only the behaviors that keep the order of its interleaving
    # (WitnessGuide in ApplyDesign.tla); the deep profile searches it again without the guide.
    for w, s in WITNESSES.items():
        cfg(f'witness-{w}', s, witness=w, invs=['WitnessUnreached'], constraint='WitnessGuide',
            comment=f'Interleaving {w} of section 11.3: its monitor reaches the end (WitnessUnreached violated),\n'
                    'searched in the order of the interleaving (WitnessGuide).',
            expect='invariant:WitnessUnreached')
    for w, s in WITNESSES.items():
        cfg(f'witness-{w}-unguided-deep', s, witness=w, invs=['WitnessUnreached'], deep=True,
            comment=f'Interleaving {w} of section 11.3 without WitnessGuide: its monitor reaches the end\n'
                    '(WitnessUnreached violated) in a search of every behavior.',
            expect='invariant:WitnessUnreached')
    cfg('progress-converge', 'progress-clean', spec='FairSpec', props=['Converges', 'RetirementCompletes'],
        comment='Executable intent without failures: converges for good and unprotected roots are retired.')
    cfg('progress-held-reported', 'progress-held', spec='FairSpec', props=['HeldIsReported'],
        comment='An owner holds an object the candidate defers and may never let go: the status says so.')
    cfg('progress-held-unreported', 'progress-held', spec='FairSpec', off=('GReportHeld',), props=['HeldIsReported'],
        expect='property:HeldIsReported',
        comment='Negative control: without the report the refusal stays in silence.')
    cfg('progress-held-converge', 'progress-held', spec='FairSpecReleased', props=['Converges', 'RetirementCompletes', 'Resolves'],
        comment='An owner that lets go at some point: the candidate converges once it does.')
    cfg('progress-held-converge-never-released', 'progress-held', spec='FairSpec', props=['Converges'],
        expect='property:Converges',
        comment='Negative control: an owner that never lets go keeps the candidate from converging, so the held case is exercised.')
    cfg('progress-held-deadline', 'progress-held-deadline', spec='FairSpecDeadline', props=['Resolves'],
        comment='An owner that may never let go of an object taken before the certification: the core ends the operation and the cell compensates.')
    cfg('progress-converge-without-content-protection', 'progress-clean', spec='FairSpec', off=('GContentProtect',),
        props=['RetirementCompletes'], expect='property:RetirementCompletes',
        comment='Negative control: protected by the references a root had at its creation, a server a reused worker\n'
                'no longer refers to is never retired (#1719).')
    cfg('progress-compensate-reuse-deep', 'progress-compensate-reuse-deep', spec='FairSpec', props=['RetirementCompletesOnceSettled'],
        comment='A candidate reusing roots of the confirmed revision fails: once it is given up, the confirmed\n'
                'revision writes them again and what the candidate made is retired (#1719).')
    cfg('progress-compensate-reuse-without-confirmed-rewrite', 'progress-compensate-reuse', spec='FairSpec', off=('GConfirmedRewrite',),
        props=['RetirementCompletesOnceSettled'], expect='property:RetirementCompletesOnceSettled',
        comment='Negative control: a cell that writes only the revision the spec names never writes the confirmed\n'
                "revision's reused roots again after it gave up the candidate, so nothing is retired (#1719).")
    cfg('progress-reroute', 'progress-reroute', spec='FairSpec', props=['Converges', 'RetirementCompletes'],
        comment='The route moves through a new routes root: the replaced IngressRoute goes, every router serves\n'
                'the confirmed revision, and the instance it replaced is retired.')
    cfg('progress-reroute-reuse-deep', 'progress-reroute-reuse-deep', spec='FairSpec', props=['Converges', 'RetirementCompletes'],
        comment='The route moves through new routes roots across three revisions, C reusing roots of A and B.')
    cfg('progress-reroute-without-stale-route-first', 'progress-reroute', spec='FairSpec', off=('GStaleRouteFirst',),
        props=['Converges'], expect='property:Converges',
        comment='Negative control: the replaced IngressRoute waits for the instance it leads to, which a router\n'
                'that holds both keeps serving, so neither ever goes (#1719).')
    cfg('progress-resolve', 'progress', spec='FairSpec', props=['Resolves', 'RetirementCompletes'],
        comment='A transient failure: the intent ends active or compensated, serving its content.')
    cfg('progress-resolve-without-deadline', 'progress-nodeadline', spec='FairSpec', props=['Resolves'],
        expect='property:Resolves',
        comment='Negative control: without the core ending an operation in flight, a lost answer and a compensation wait forever.')
    cfg('progress-compensate', 'progress', spec='FairSpec', feasible=False, props=['CompensationCompletes'],
        comment='Inexecutable intent: compensation completes with the confirmed content.')
    cfg('progress-compensate-without-restore', 'progress', spec='FairSpec', feasible=False, off=('GRestore',),
        props=['CompensationCompletes'], comment='Negative control: without restoration the compensation never completes.',
        expect='property:CompensationCompletes')
    cfg('progress-canary', 'progress-canary', spec='FairSpec', props=['Resolves'],
        comment='Canary with losses before and after the first certification and late analyses: the intent ends.')
    cfg('progress-canary-without-initial-recovery', 'progress-canary', spec='FairSpec', off=('GRecoverInitial',),
        props=['Resolves'], expect='property:Resolves',
        comment='Negative control: a loss before the first certification leaves nothing to recover to.')
    cfg('progress-canary-without-bound-result', 'progress-canary', spec='FairSpec', off=('GResultBound',),
        props=['Resolves'], expect='property:Resolves',
        comment='Negative control: a late result of an older analysis blocks the current step.')
    cfg('progress-issuance-deep', 'progress-issuance-deep', spec='FairSpec', props=['Resolves', 'RetirementCompletes'],
        comment='Issuance on: retired roots end gone with their Secrets.')
    cfg('progress-deletion', 'progress-deletion', spec='FairSpec', props=['DeletionCompletes'],
        comment='Deletion with evidence ends acknowledged and empty.')
    cfg('progress-deletion-without-evidence', 'progress-deletion', spec='FairSpec', evidence=False,
        props=['DeletionCompletes'], comment='Negative control: without evidence of a crashed write the deletion does not end.',
        expect='property:DeletionCompletes')
    cfg('progress-handoff', 'progress-handoff', spec='FairSpec', props=['HeldReleased'],
        comment='A patch in three requests, with conflicts, lost answers and a change of leader: every held entry goes back.')
    cfg('progress-handoff-without-rename-back', 'progress-handoff', spec='FairSpec', off=('GRenameBack',),
        props=['HeldReleased'], expect='property:HeldReleased',
        comment='Negative control: without the rename back the attempt keeps the fields.')
    cfg('progress-handoff-without-recovery', 'progress-handoff', spec='FairSpec', off=('GRecoverHeld',),
        props=['HeldReleased'], expect='property:HeldReleased',
        comment='Negative control: an entry the old leader left held is never handed back.')
    cfg('progress-admission-refusal', 'progress-deletion', spec='FairSpec', evidence=False,
        props=['AdmissionRefusalEnds'],
        comment='No audit log: an attempt of the operator the admission chain refused after the barrier recorded it ends on its answer.')
    cfg('progress-admission-refusal-without-answer', 'progress-deletion', spec='FairSpec', evidence=False,
        off=('GAdmissionAnswer',), props=['AdmissionRefusalEnds'], expect='property:AdmissionRefusalEnds',
        comment='Negative control, the code before #1246: no 5xx is an answer, and with no audit log the attempt never ends.')
    cfg('progress-admission-refusal-without-tombstone', 'progress-deletion', spec='FairSpec', evidence=False,
        off=('GTombstone',), props=['AdmissionRefusalEnds'], expect='property:AdmissionRefusalEnds',
        comment='Negative control: the barrier records the attempt after the operator settled its answer, and nothing ends it.')
    cfg('pending-without-evidence', 'progress-deletion', spec='FairSpec', evidence=False,
        props=['LostStaysPending'], comment='Without evidence the deletion stays pending, reserve kept, no ACK.')

emit_all()
# The check.sh lines: deep scenarios and the unguided witnesses run in the deep profile only.
with open(os.path.join(OUT, 'apply-design-checks.txt'), 'w') as f:
    for name, profile, expect in CHECKS:
        f.write(f"{profile} apply-design-{name} {expect}\n")
