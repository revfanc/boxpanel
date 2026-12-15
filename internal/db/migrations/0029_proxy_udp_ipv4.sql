-- Do not deliver IPv4 compatibility settings to entries that cannot apply them.
DROP VIEW exit_choices;
CREATE VIEW exit_choices AS
 WITH targets(target,name,server_id,min_protocol) AS (
 SELECT 's:'||id,name,id,8 FROM servers UNION ALL SELECT 'p:'||id,name,NULL,
   CASE WHEN json_extract(proxy,'$.udp_ipv4') THEN 15 ELSE 8 END FROM proxies)
 SELECT e.id entry_id,t.target,t.name,CASE
 WHEN e.id=t.server_id THEN 'self'
 WHEN s.reason='removed' THEN 'removed'
 WHEN NOT e.is_local AND e.protocol<t.min_protocol THEN 'upgrade_required'
 WHEN s.reason<>'' THEN s.reason
 WHEN s.id IS NOT NULL AND (e.exit_address='' OR (instr(s.exit_address,':')>0)<>(instr(e.exit_address,':')>0)) THEN 'address_required'
 ELSE '' END reason
 FROM servers e CROSS JOIN targets t LEFT JOIN exit_server_state s ON s.id=t.server_id WHERE e.status<>'removed';
