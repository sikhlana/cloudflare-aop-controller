# Spec Delta

## MODIFIED Requirements

### Requirement: Minting needs a valid CA the bundle trusts
The controller SHALL mint only with a CA Secret whose certificate and key match, whose certificate hasn't expired and whose certificate is in the trusted-siblings bundle. Otherwise it SHALL mint nothing, leave existing leaves and links in managed zones as they are, and report the problem. Clearing a zone needs no CA, since it mints nothing, and goes ahead without one.

#### Scenario: CA Secret missing
- **WHEN** the CA Secret doesn't exist or lacks `tls.crt` or `tls.key`
- **THEN** no leaf is uploaded, existing leaves stay uploaded and linked, and the problem is reported

#### Scenario: Key doesn't match the certificate
- **WHEN** the CA Secret's key doesn't match its certificate
- **THEN** no leaf is uploaded and the problem is reported

#### Scenario: CA outside the bundle
- **WHEN** the CA Secret switches to a CA the trusted-siblings bundle doesn't hold
- **THEN** no leaf is minted with it, existing leaves keep working until they expire, and the problem is reported

#### Scenario: Expired CA
- **WHEN** the CA Secret's certificate has expired
- **THEN** no leaf is minted and the problem is reported

#### Scenario: CA Secret missing while clearing
- **WHEN** the CA Secret doesn't exist and `example.org`, listed for clearing, holds own links and leaves
- **THEN** the own links in `example.org` are voided and the own leaves there deleted
