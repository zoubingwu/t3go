-- if missing auth_pairing_links proof_key_thumbprint
ALTER TABLE auth_pairing_links
      ADD COLUMN proof_key_thumbprint TEXT;
-- end if
