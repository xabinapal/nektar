package main

import (
	"fmt"
	"net/url"
	"slices"
)

var tables = []string{
	"tgw-rtb-00000000000000001", // AWS default
	"tgw-rtb-00000000000000002", // return traffic
	"tgw-rtb-00000000000000003", // production
	"tgw-rtb-00000000000000004", // shared
}

func (s *serverState) routing(action string, q url.Values) (string, string) {
	if action == "DescribeTransitGatewayRouteTables" {
		if q.Get("Filter.1.Name") != "transit-gateway-id" {
			return "", "InvalidParameterValue"
		}
		var items string
		if q.Get("Filter.1.Value.1") == gatewayID {
			for _, id := range tables {
				items += fmt.Sprintf("<item><transitGatewayRouteTableId>%s</transitGatewayRouteTableId><transitGatewayId>%s</transitGatewayId><state>available</state></item>", id, gatewayID)
			}
		}
		return "<transitGatewayRouteTables>" + items + "</transitGatewayRouteTables>", ""
	}
	id := q.Get("TransitGatewayAttachmentId")
	if action == "DescribeTransitGatewayAttachments" {
		id = q.Get("TransitGatewayAttachmentIds.1")
	}
	i := slices.IndexFunc(s.Attachments, func(a attachment) bool { return a.ID == id && a.State == "available" })
	if i < 0 {
		return "", "InvalidTransitGatewayAttachmentID.NotFound"
	}
	a := &s.Attachments[i]
	switch action {
	case "DescribeTransitGatewayAttachments":
		var assoc string
		if a.Association != "" {
			assoc = "<association>" + element("transitGatewayRouteTableId", a.Association) + "<state>associated</state></association>"
		}
		return fmt.Sprintf("<transitGatewayAttachments><item><transitGatewayAttachmentId>%s</transitGatewayAttachmentId><transitGatewayId>%s</transitGatewayId><resourceType>connect</resourceType><state>available</state>%s</item></transitGatewayAttachments>", id, gatewayID, assoc), ""
	case "GetTransitGatewayAttachmentPropagations":
		var items string
		for _, t := range a.Propagation {
			items += "<item>" + element("transitGatewayRouteTableId", t) + "<state>enabled</state></item>"
		}
		if a.Disabling != "" {
			items += "<item>" + element("transitGatewayRouteTableId", a.Disabling) + "<state>disabling</state></item>"
		}
		return "<transitGatewayAttachmentPropagations>" + items + "</transitGatewayAttachmentPropagations>", ""
	}
	table := q.Get("TransitGatewayRouteTableId")
	if !slices.Contains(tables, table) {
		return "", "InvalidRouteTableID.NotFound"
	}
	switch action {
	case "AssociateTransitGatewayRouteTable":
		if a.Association != "" {
			return "", "Resource.AlreadyAssociated"
		}
		a.Association = table
	case "DisassociateTransitGatewayRouteTable":
		if a.Association != table {
			return "", "InvalidParameterValue"
		}
		a.Association = ""
	case "EnableTransitGatewayRouteTablePropagation":
		if !slices.Contains(a.Propagation, table) {
			a.Propagation = append(a.Propagation, table)
		}
	case "DisableTransitGatewayRouteTablePropagation":
		// The lab can hold a transition until it observes withdrawal.
		a.Disabling = ""
		if q.Get("Hold") == "true" {
			a.Disabling = table
		}
		a.Propagation = slices.DeleteFunc(a.Propagation, func(t string) bool { return t == table })
	default:
		return "", "InvalidAction"
	}
	return "", ""
}
