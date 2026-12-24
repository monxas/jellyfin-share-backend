-- Share updates used to be audited with the new password in clear text.
UPDATE audit_logs
SET details = details #- '{updates,password}'
WHERE event_type = 'share_updated'
  AND details #> '{updates,password}' IS NOT NULL;
