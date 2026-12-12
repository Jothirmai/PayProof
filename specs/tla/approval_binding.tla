---- MODULE approval_binding ----
EXTENDS Naturals, FiniteSets

CONSTANTS Purchases, Deadline, Unsafe
VARIABLES granted, revoked, clock, reserved, confirmations, unapproved

vars == <<granted, revoked, clock, reserved, confirmations, unapproved>>

Init ==
  /\ granted = FALSE
  /\ revoked = FALSE
  /\ clock = 0
  /\ reserved = {}
  /\ confirmations = {}
  /\ unapproved = FALSE

Active == granted /\ ~revoked /\ clock < Deadline

Grant ==
  /\ ~granted /\ ~revoked /\ clock < Deadline
  /\ granted' = TRUE
  /\ UNCHANGED <<revoked, clock, reserved, confirmations, unapproved>>

Reserve(p) ==
  /\ Active /\ p \notin reserved
  /\ Unsafe \/ reserved = {}
  /\ reserved' = reserved \cup {p}
  /\ UNCHANGED <<granted, revoked, clock, confirmations, unapproved>>

Confirm(p) ==
  /\ p \in reserved /\ p \notin confirmations
  /\ Unsafe \/ (Active /\ confirmations = {})
  /\ confirmations' = confirmations \cup {p}
  /\ unapproved' = (unapproved \/ ~Active)
  /\ UNCHANGED <<granted, revoked, clock, reserved>>

Revoke ==
  /\ granted /\ ~revoked
  /\ revoked' = TRUE
  /\ UNCHANGED <<granted, clock, reserved, confirmations, unapproved>>

Tick ==
  /\ clock < Deadline
  /\ clock' = clock + 1
  /\ UNCHANGED <<granted, revoked, reserved, confirmations, unapproved>>

Next == Grant \/ Revoke \/ Tick \/ (\E p \in Purchases : Reserve(p) \/ Confirm(p))
Spec == Init /\ [][Next]_vars

SingleUse == Cardinality(confirmations) <= 1
AuthorityAtDispatch == ~unapproved
====
