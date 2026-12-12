---- MODULE webhook_dedupe ----
EXTENDS Naturals, FiniteSets

CONSTANTS Workers, Events, Unsafe
VARIABLES phase, event, absent, processed, effects

vars == <<phase, event, absent, processed, effects>>

Init ==
  /\ phase = [w \in Workers |-> "idle"]
  /\ event = [w \in Workers |-> "none"]
  /\ absent = [w \in Workers |-> FALSE]
  /\ processed = {}
  /\ effects = 0

Read(w, e) ==
  /\ phase[w] = "idle"
  /\ phase' = [phase EXCEPT ![w] = "read"]
  /\ event' = [event EXCEPT ![w] = e]
  /\ absent' = [absent EXCEPT ![w] = (effects = 0)]
  /\ UNCHANGED <<processed, effects>>

Commit(w) ==
  /\ phase[w] = "read"
  /\ phase' = [phase EXCEPT ![w] = "committed"]
  /\ processed' = processed \cup {event[w]}
  /\ effects' = IF Unsafe THEN (IF absent[w] THEN effects + 1 ELSE effects)
                           ELSE (IF effects = 0 THEN 1 ELSE effects)
  /\ UNCHANGED <<event, absent>>

AckOrCrash(w) ==
  /\ phase[w] = "committed"
  /\ phase' = [phase EXCEPT ![w] = "idle"]
  /\ UNCHANGED <<event, absent, processed, effects>>

Next == \E w \in Workers :
  (\E e \in Events : Read(w,e)) \/ Commit(w) \/ AckOrCrash(w)

Spec == Init /\ [][Next]_vars

AtMostOneEffect == effects <= 1
CommitHasEffect == processed = {} \/ effects > 0
====
