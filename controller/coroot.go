package controller

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"strings"

	corootv1 "github.io/coroot/operator/api/v1"
	"golang.org/x/exp/maps"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	networkingv1beta1 "k8s.io/api/networking/v1beta1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"
)

func (r *CorootReconciler) validateCoroot(ctx context.Context, cr *corootv1.Coroot, configEnvs ConfigEnvs) []string {
	logger := log.FromContext(ctx)
	var errors []string
	logErr := func(msg string, args ...any) {
		e := fmt.Sprintf(msg, args...)
		errors = append(errors, e)
		logger.Error(fmt.Errorf("misconfigured"), e)
	}

	if cr.Spec.Replicas > 1 && cr.Spec.Postgres == nil {
		logErr("Coroot requires Postgres to run multiple replicas. Falling back to 1 replica.")
		cr.Spec.Replicas = 1
	}

	if cr.Spec.Service.Port == 0 {
		cr.Spec.Service.Port = 8080
	}
	if !cr.Spec.GRPC.Disabled && cr.Spec.Service.GRPCPort == 0 {
		cr.Spec.Service.GRPCPort = 4317
	}
	if (cr.Spec.TLS != nil || cr.Spec.HTTPDisabled) && cr.Spec.Service.HTTPSPort == 0 {
		cr.Spec.Service.HTTPSPort = 8443
	}

	if s3 := cr.Spec.Clickhouse.S3; s3 != nil {
		storageSize := cr.Spec.Clickhouse.Storage.Size
		if storageSize.IsZero() {
			storageSize, _ = resource.ParseQuantity("100Gi")
		}
		cacheSize := s3.CacheSize
		if cacheSize.IsZero() {
			cacheSize, _ = resource.ParseQuantity("10Gi")
		}
		if cacheSize.Cmp(storageSize) >= 0 {
			logErr("ClickHouse S3 cache size (%s) must be less than storage size (%s).", cacheSize.String(), storageSize.String())
		}
		if !strings.HasSuffix(s3.Endpoint, "/") {
			s3.Endpoint += "/"
		}
	}

	var err error

	if tls := cr.Spec.TLS; tls != nil {
		ok := true
		if _, err = r.GetSecret(ctx, cr, tls.CertSecret); err != nil {
			logErr("Failed to get TLS Cert: %s.", err.Error())
			ok = false
		}
		if _, err = r.GetSecret(ctx, cr, tls.KeySecret); err != nil {
			logErr("Failed to get TLS Key: %s.", err.Error())
			ok = false
		}
		if !ok {
			cr.Spec.TLS = nil
		}
	}

	if s := cr.Spec.AuthBootstrapAdminPasswordSecret; s != nil {
		if _, err = r.GetSecret(ctx, cr, s); err != nil {
			logErr("Failed to get Admin Password: %s.", err.Error())
			cr.Spec.AuthBootstrapAdminPasswordSecret = nil
			cr.Spec.AuthBootstrapAdminPassword = ""
		}
	}

	if cc := cr.Spec.CorootCloud; cc != nil {
		if cc.APIKeySecret != nil {
			if _, err = r.GetSecret(ctx, cr, cc.APIKeySecret); err != nil {
				logErr("Failed to get Coroot Cloud API Key: %s", err.Error())
			} else {
				cc.APIKey = configEnvs.Add(cc.APIKeySecret)
			}
			cc.APIKeySecret = nil
		}
		if cc.APIKey == "" {
			logErr("Coroot Cloud API key is required.")
			cr.Spec.CorootCloud = nil
		}
	}

	apiKeySecrets := map[string][]string{}
	for i := range cr.Spec.Projects {
		p := &cr.Spec.Projects[i]
		if p.AllowPartial && len(p.MemberProjects) == 0 {
			logErr("Project %s: allowPartial requires memberProjects.", p.Name)
			p.AllowPartial = false
		}
		if rc := p.RemoteCoroot; rc != nil {
			if rc.ApiKeySecret != nil {
				if _, err = r.GetSecret(ctx, cr, rc.ApiKeySecret); err != nil {
					logErr("Failed to get Remote Coroot API Key: %s", err.Error())
				} else {
					rc.ApiKey = configEnvs.Add(rc.ApiKeySecret)
				}
				rc.ApiKeySecret = nil
			}
			if rc.Url == "" || rc.ApiKey == "" || rc.MetricResolution == "" {
				logErr("Remote Coroot requires url, apiKey, and metricResolution.")
				p.RemoteCoroot = nil
			}
		}
		for i, k := range p.ApiKeys {
			if k.KeySecret != nil {
				apiKeySecrets[k.KeySecret.Name] = append(apiKeySecrets[k.KeySecret.Name], k.KeySecret.Key)
				p.ApiKeys[i].Key = configEnvs.Add(k.KeySecret)
				p.ApiKeys[i].KeySecret = nil
			}
		}
		if p.NotificationIntegrations != nil {
			if slack := p.NotificationIntegrations.Slack; slack != nil {
				if slack.TokenSecret != nil {
					if _, err = r.GetSecret(ctx, cr, slack.TokenSecret); err != nil {
						logErr("Failed to get Slack Token: %s.", err.Error())
					} else {
						slack.Token = configEnvs.Add(slack.TokenSecret)
					}
					slack.TokenSecret = nil
				}
				if slack.Token == "" {
					p.NotificationIntegrations.Slack = nil
				}
			}
			if teams := p.NotificationIntegrations.Teams; teams != nil {
				if teams.WebhookURLSecret != nil {
					if _, err = r.GetSecret(ctx, cr, teams.WebhookURLSecret); err != nil {
						logErr("Failed to get MS Teams Webhook URL: %s.", err.Error())
					} else {
						teams.WebhookURL = configEnvs.Add(teams.WebhookURLSecret)
					}
					teams.WebhookURLSecret = nil
				}
				var channels []corootv1.NotificationIntegrationTeamsChannelSpec
				for _, ch := range teams.Channels {
					if ch.WebhookURLSecret != nil {
						if _, err = r.GetSecret(ctx, cr, ch.WebhookURLSecret); err != nil {
							logErr("Failed to get MS Teams Webhook URL for channel %s: %s.", ch.Name, err.Error())
						} else {
							ch.WebhookURL = configEnvs.Add(ch.WebhookURLSecret)
						}
						ch.WebhookURLSecret = nil
					}
					if ch.Name == "" || ch.WebhookURL == "" {
						logErr("MS Teams channel requires name and webhookURL.")
						continue
					}
					channels = append(channels, ch)
				}
				teams.Channels = channels
				if teams.WebhookURL != "" && len(teams.Channels) > 0 {
					logErr("MS Teams webhookURL is deprecated and cannot be used together with channels; using channels.")
					teams.WebhookURL = ""
				}
				if teams.WebhookURL == "" && len(teams.Channels) == 0 {
					p.NotificationIntegrations.Teams = nil
				} else if len(teams.Channels) > 0 {
					defaultChannel := teams.DefaultChannel
					if defaultChannel == "" {
						defaultChannel = "default"
					}
					found := false
					for _, ch := range teams.Channels {
						if ch.Name == defaultChannel {
							found = true
							break
						}
					}
					if !found {
						logErr("MS Teams defaultChannel must be one of the configured channels.")
						p.NotificationIntegrations.Teams = nil
					}
				}
			}
			if pagerduty := p.NotificationIntegrations.Pagerduty; pagerduty != nil {
				if pagerduty.IntegrationKeySecret != nil {
					if _, err = r.GetSecret(ctx, cr, pagerduty.IntegrationKeySecret); err != nil {
						logErr("Failed to get PagerDuty Integration Key: %s.", err.Error())
					} else {
						pagerduty.IntegrationKey = configEnvs.Add(pagerduty.IntegrationKeySecret)
					}
					pagerduty.IntegrationKeySecret = nil
				}
				if pagerduty.IntegrationKey == "" {
					p.NotificationIntegrations.Pagerduty = nil
				}
			}
			if opsgenie := p.NotificationIntegrations.Opsgenie; opsgenie != nil {
				if opsgenie.ApiKeySecret != nil {
					if _, err = r.GetSecret(ctx, cr, opsgenie.ApiKeySecret); err != nil {
						logErr("Failed to get Opsgenie API Key: %s", err.Error())
					} else {
						opsgenie.ApiKey = configEnvs.Add(opsgenie.ApiKeySecret)
					}
					opsgenie.ApiKeySecret = nil
				}
				if opsgenie.ApiKey == "" {
					p.NotificationIntegrations.Opsgenie = nil
				}
			}
			if awsOpsAgent := p.NotificationIntegrations.AWSOpsAgent; awsOpsAgent != nil {
				var agents []corootv1.NotificationIntegrationAWSOpsAgentAgentSpec
				for _, a := range awsOpsAgent.Agents {
					if a.SecretSecret != nil {
						if _, err = r.GetSecret(ctx, cr, a.SecretSecret); err != nil {
							logErr("Failed to get AWS Ops Agent webhook secret for agent %s: %s.", a.Name, err.Error())
						} else {
							a.Secret = configEnvs.Add(a.SecretSecret)
						}
						a.SecretSecret = nil
					}
					if a.Name == "" || a.WebhookURL == "" || a.Secret == "" {
						logErr("AWS Ops Agent agent requires name, webhookURL and secret.")
						continue
					}
					agents = append(agents, a)
				}
				awsOpsAgent.Agents = agents
				if len(awsOpsAgent.Agents) == 0 {
					p.NotificationIntegrations.AWSOpsAgent = nil
				} else {
					defaultAgent := awsOpsAgent.DefaultAgent
					if defaultAgent == "" {
						defaultAgent = "default"
					}
					found := false
					for _, a := range awsOpsAgent.Agents {
						if a.Name == defaultAgent {
							found = true
							break
						}
					}
					if !found {
						logErr("AWS Ops Agent defaultAgent must be one of the configured agents.")
						p.NotificationIntegrations.AWSOpsAgent = nil
					}
				}
			}
			if webhook := p.NotificationIntegrations.Webhook; webhook != nil {
				if basicAuth := webhook.BasicAuth; basicAuth != nil {
					if basicAuth.PasswordSecret != nil {
						if _, err = r.GetSecret(ctx, cr, basicAuth.PasswordSecret); err != nil {
							logErr("Failed to get Webhook Basic Auth password: %s", err.Error())
						} else {
							basicAuth.Password = configEnvs.Add(basicAuth.PasswordSecret)
						}
						basicAuth.PasswordSecret = nil
					}
					if basicAuth.Username == "" || basicAuth.Password == "" {
						webhook.BasicAuth = nil
					}
				}
				if webhook.Incidents && webhook.IncidentTemplate == "" {
					webhook.Incidents = false
				}
				if webhook.Deployments && webhook.DeploymentTemplate == "" {
					webhook.Deployments = false
				}
				if webhook.Url == "" {
					p.NotificationIntegrations.Webhook = nil
				}
			}
		}
	}

	for i := range cr.Spec.ServiceAccounts {
		sa := &cr.Spec.ServiceAccounts[i]
		for i, k := range sa.ApiKeys {
			if k.KeySecret != nil {
				apiKeySecrets[k.KeySecret.Name] = append(apiKeySecrets[k.KeySecret.Name], k.KeySecret.Key)
				sa.ApiKeys[i].Key = configEnvs.Add(k.KeySecret)
				sa.ApiKeys[i].KeySecret = nil
			}
		}
	}

	for name, keys := range apiKeySecrets {
		r.CreateOrUpdateSecret(ctx, cr, name, keys, 32, true)
	}

	if ee := cr.Spec.EnterpriseEdition; ee != nil {
		if ee.LicenseKeySecret != nil {
			if _, err = r.GetSecret(ctx, cr, ee.LicenseKeySecret); err != nil {
				logErr("Failed to get License Key: %s.", err.Error())
			}
		}
		if sso := cr.Spec.SSO; sso != nil && sso.Enabled {
			valid := false
			if oidc := sso.OIDC; oidc != nil {
				if oidc.ClientSecretSecret != nil {
					if _, err = r.GetSecret(ctx, cr, oidc.ClientSecretSecret); err != nil {
						logErr("Failed to get OIDC Client Secret: %s", err.Error())
					} else {
						oidc.ClientSecret = configEnvs.Add(oidc.ClientSecretSecret)
					}
					oidc.ClientSecretSecret = nil
				}
				if oidc.IssuerURL != "" && oidc.ClientID != "" && oidc.ClientSecret != "" {
					sso.Provider = "oidc"
					valid = true
				} else {
					logErr("OIDC SSO requires issuerURL, clientID, and clientSecret")
				}
			} else if saml := sso.SAML; saml != nil {
				metadata := saml.Metadata
				if saml.MetadataSecret != nil {
					if metadata, err = r.GetSecret(ctx, cr, saml.MetadataSecret); err != nil {
						logErr("Failed to get SAML Identity Provider Metadata: %s", err.Error())
					} else {
						saml.Metadata = configEnvs.Add(saml.MetadataSecret)
					}
					saml.MetadataSecret = nil
				}
				if metadata != "" {
					if err = ValidateSamlIdentityProviderMetadata(metadata); err != nil {
						logErr("Invalid SAML Identity Provider Metadata: %s", err.Error())
						saml.Metadata = ""
					} else {
						sso.Provider = "saml"
						valid = true
					}
				}
			} else {
				logErr("SSO is enabled but neither saml nor oidc configuration is provided")
			}
			if !valid {
				sso.Enabled = false
			}
		}
		if ai := cr.Spec.AI; ai != nil && ai.Provider != "" {
			switch ai.Provider {
			case "anthropic":
				if anthropic := ai.Anthropic; anthropic != nil {
					if anthropic.APIKeySecret != nil {
						if _, err = r.GetSecret(ctx, cr, anthropic.APIKeySecret); err != nil {
							logErr("Failed to get Anthropic API Key: %s", err.Error())
						} else {
							anthropic.APIKey = configEnvs.Add(anthropic.APIKeySecret)
						}
						anthropic.APIKeySecret = nil
					}
					if anthropic.APIKey == "" {
						ai.Anthropic = nil
					}
				}
				if ai.Anthropic == nil {
					ai.Provider = ""
				}
			case "openai":
				if openai := ai.OpenAI; openai != nil {
					if openai.APIKeySecret != nil {
						if _, err = r.GetSecret(ctx, cr, openai.APIKeySecret); err != nil {
							logErr("Failed to get OpenAI API Key: %s", err.Error())
						} else {
							openai.APIKey = configEnvs.Add(openai.APIKeySecret)
						}
						openai.APIKeySecret = nil
					}
					if openai.APIKey == "" {
						ai.OpenAI = nil
					}
				}
				if ai.OpenAI == nil {
					ai.Provider = ""
				}
			case "openai_compatible":
				if openaiCompatible := ai.OpenAICompatible; openaiCompatible != nil {
					if openaiCompatible.APIKeySecret != nil {
						if _, err = r.GetSecret(ctx, cr, openaiCompatible.APIKeySecret); err != nil {
							logErr("Failed to get API Key: %s", err.Error())
						} else {
							openaiCompatible.APIKey = configEnvs.Add(openaiCompatible.APIKeySecret)
						}
						openaiCompatible.APIKeySecret = nil
					}
					if openaiCompatible.APIKey == "" {
						ai.OpenAICompatible = nil
					}
				}
				if ai.OpenAICompatible == nil {
					ai.Provider = ""
				}
			default:
				logErr("Unknown AI model provider: %s", ai.Provider)
				ai.Provider = ""
			}
		}
	}

	return errors
}

func (r *CorootReconciler) corootService(cr *corootv1.Coroot) *corev1.Service {
	ls := Labels(cr, "coroot")

	s := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:        fmt.Sprintf("%s-coroot", cr.Name),
			Namespace:   cr.Namespace,
			Labels:      ls,
			Annotations: cr.Spec.Service.Annotations,
		},
	}

	var ports []corev1.ServicePort
	if !cr.Spec.HTTPDisabled {
		ports = append(ports, corev1.ServicePort{
			Name:       "http",
			Protocol:   corev1.ProtocolTCP,
			Port:       cr.Spec.Service.Port,
			TargetPort: intstr.FromString("http"),
			NodePort:   cr.Spec.Service.NodePort,
		})
	}
	if !cr.Spec.GRPC.Disabled {
		ports = append(ports, corev1.ServicePort{
			Name:       "grpc",
			Protocol:   corev1.ProtocolTCP,
			Port:       cr.Spec.Service.GRPCPort,
			TargetPort: intstr.FromString("grpc"),
			NodePort:   cr.Spec.Service.GRPCNodePort,
		})
	}
	if cr.Spec.Service.HTTPSPort != 0 {
		ports = append(ports, corev1.ServicePort{
			Name:       "https",
			Protocol:   corev1.ProtocolTCP,
			Port:       cr.Spec.Service.HTTPSPort,
			TargetPort: intstr.FromString("https"),
			NodePort:   cr.Spec.Service.HTTPSNodePort,
		})
	}

	s.Spec = corev1.ServiceSpec{
		Selector: ls,
		Type:     cr.Spec.Service.Type,
		Ports:    ports,
	}

	return s
}

func (r *CorootReconciler) corootPVCs(cr *corootv1.Coroot) []*corev1.PersistentVolumeClaim {
	ls := Labels(cr, "coroot")

	size := cr.Spec.Storage.Size
	if size.IsZero() {
		size, _ = resource.ParseQuantity("10Gi")
	}
	replicas := cr.Spec.Replicas
	if replicas == 0 {
		replicas = 1
	}

	var res []*corev1.PersistentVolumeClaim
	for replica := 0; replica < replicas; replica++ {
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:        fmt.Sprintf("data-%s-coroot-%d", cr.Name, replica),
				Namespace:   cr.Namespace,
				Labels:      ls,
				Annotations: cr.Spec.Storage.Annotations,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: size,
					},
				},
				StorageClassName: cr.Spec.Storage.ClassName,
			},
		}
		res = append(res, pvc)
	}
	return res
}

func (r *CorootReconciler) corootIngressV1(cr *corootv1.Coroot) *networkingv1.Ingress {
	ls := Labels(cr, "ingress")
	i := &networkingv1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name,
			Namespace: cr.Namespace,
			Labels:    ls,
		},
	}
	if cr.Spec.Ingress == nil {
		return i
	}
	i.Annotations = cr.Spec.Ingress.Annotations
	path := cr.Spec.Ingress.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	portName := "http"
	if cr.Spec.HTTPDisabled {
		portName = "https"
	}
	i.Spec = networkingv1.IngressSpec{
		IngressClassName: cr.Spec.Ingress.ClassName,
		Rules: []networkingv1.IngressRule{{
			Host: cr.Spec.Ingress.Host,
			IngressRuleValue: networkingv1.IngressRuleValue{
				HTTP: &networkingv1.HTTPIngressRuleValue{
					Paths: []networkingv1.HTTPIngressPath{{
						Path:     path,
						PathType: ptr.To(networkingv1.PathTypePrefix),
						Backend: networkingv1.IngressBackend{
							Service: &networkingv1.IngressServiceBackend{
								Name: fmt.Sprintf("%s-coroot", cr.Name),
								Port: networkingv1.ServiceBackendPort{
									Name: portName,
								},
							},
						},
					}},
				},
			},
		}},
	}
	if cr.Spec.Ingress.TLS != nil {
		i.Spec.TLS = append(i.Spec.TLS, *cr.Spec.Ingress.TLS)
	}
	return i
}

func (r *CorootReconciler) corootIngressV1Beta1(cr *corootv1.Coroot) *networkingv1beta1.Ingress {
	ls := Labels(cr, "ingress")
	i := &networkingv1beta1.Ingress{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name,
			Namespace: cr.Namespace,
			Labels:    ls,
		},
	}
	if cr.Spec.Ingress == nil {
		return i
	}
	i.Annotations = maps.Clone(cr.Spec.Ingress.Annotations)
	// Set IngressClass via annotation for v1beta1
	if cr.Spec.Ingress.ClassName != nil {
		if i.Annotations == nil {
			i.Annotations = map[string]string{}
		}
		i.Annotations["kubernetes.io/ingress.class"] = *cr.Spec.Ingress.ClassName
	}
	path := cr.Spec.Ingress.Path
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	pathType := networkingv1beta1.PathTypePrefix
	portName := "http"
	if cr.Spec.HTTPDisabled {
		portName = "https"
	}
	i.Spec = networkingv1beta1.IngressSpec{
		Rules: []networkingv1beta1.IngressRule{{
			Host: cr.Spec.Ingress.Host,
			IngressRuleValue: networkingv1beta1.IngressRuleValue{
				HTTP: &networkingv1beta1.HTTPIngressRuleValue{
					Paths: []networkingv1beta1.HTTPIngressPath{{
						Path:     path,
						PathType: &pathType,
						Backend: networkingv1beta1.IngressBackend{
							ServiceName: fmt.Sprintf("%s-coroot", cr.Name),
							ServicePort: intstr.FromString(portName),
						},
					}},
				},
			},
		}},
	}
	if cr.Spec.Ingress.TLS != nil {
		i.Spec.TLS = append(i.Spec.TLS, networkingv1beta1.IngressTLS{
			Hosts:      cr.Spec.Ingress.TLS.Hosts,
			SecretName: cr.Spec.Ingress.TLS.SecretName,
		})
	}
	return i
}

func (r *CorootReconciler) corootDeployment(cr *corootv1.Coroot) *appsv1.Deployment {
	ls := Labels(cr, "coroot")
	d := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name + "-coroot",
			Namespace: cr.Namespace,
			Labels:    ls,
		},
	}
	return d
}

func (r *CorootReconciler) corootStatefulSet(cr *corootv1.Coroot, configEnvs ConfigEnvs, configHash string) *appsv1.StatefulSet {
	ls := Labels(cr, "coroot")
	ss := &appsv1.StatefulSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name + "-coroot",
			Namespace: cr.Namespace,
			Labels:    ls,
		},
	}

	refreshInterval := cmp.Or(cr.Spec.MetricsRefreshInterval, corootv1.DefaultMetricRefreshInterval)

	var ports []corev1.ContainerPort
	if !cr.Spec.HTTPDisabled {
		ports = append(ports, corev1.ContainerPort{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP})
	}
	volumes := []corev1.Volume{
		{
			Name: "config",
			VolumeSource: corev1.VolumeSource{
				ConfigMap: &corev1.ConfigMapVolumeSource{
					LocalObjectReference: corev1.LocalObjectReference{
						Name: cr.Name + "-coroot",
					},
				},
			},
		},
	}
	volumeMounts := []corev1.VolumeMount{
		{Name: "config", MountPath: "/config", ReadOnly: true},
		{Name: "data", MountPath: "/data"},
	}
	env := []corev1.EnvVar{
		{Name: "GLOBAL_REFRESH_INTERVAL", Value: refreshInterval},
		{Name: "INSTALLATION_TYPE", Value: "k8s-operator"},
	}
	if cr.Spec.HTTPDisabled {
		env = append(env, corev1.EnvVar{Name: "HTTP_DISABLED", Value: "true"})
	} else {
		env = append(env, corev1.EnvVar{Name: "LISTEN", Value: ":8080"})
	}
	httpsListen := cmp.Or(cr.Spec.HTTPSListen, ":8443")
	if cr.Spec.Service.HTTPSPort != 0 {
		env = append(env, corev1.EnvVar{Name: "HTTPS_LISTEN", Value: httpsListen})
		_, portStr, _ := strings.Cut(httpsListen, ":")
		port, _ := strconv.Atoi(portStr)
		ports = append(ports, corev1.ContainerPort{Name: "https", ContainerPort: int32(port), Protocol: corev1.ProtocolTCP})
	}
	if cr.Spec.GRPC.Disabled {
		env = append(env, corev1.EnvVar{Name: "GRPC_DISABLED", Value: "true"})
	} else {
		env = append(env, corev1.EnvVar{Name: "GRPC_LISTEN", Value: ":4317"})
		ports = append(ports, corev1.ContainerPort{Name: "grpc", ContainerPort: 4317, Protocol: corev1.ProtocolTCP})
	}
	if tls := cr.Spec.TLS; tls != nil {
		volumes = append(volumes, corev1.Volume{
			Name: "tls",
			VolumeSource: corev1.VolumeSource{
				Projected: &corev1.ProjectedVolumeSource{
					Sources: []corev1.VolumeProjection{
						{
							Secret: &corev1.SecretProjection{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: cr.Spec.TLS.CertSecret.Name,
								},
								Items: []corev1.KeyToPath{{Key: cr.Spec.TLS.CertSecret.Key, Path: "tls.crt"}},
							},
						},
						{
							Secret: &corev1.SecretProjection{
								LocalObjectReference: corev1.LocalObjectReference{
									Name: cr.Spec.TLS.KeySecret.Name,
								},
								Items: []corev1.KeyToPath{{Key: cr.Spec.TLS.KeySecret.Key, Path: "tls.key"}},
							},
						},
					},
				},
			},
		})
		volumeMounts = append(volumeMounts, corev1.VolumeMount{Name: "tls", MountPath: "/config/tls", ReadOnly: true})
	}
	if cr.Spec.CacheTTL != "" {
		env = append(env, corev1.EnvVar{Name: "CACHE_TTL", Value: cr.Spec.CacheTTL})
	}
	if cr.Spec.MetricsTTL != "" {
		env = append(env, corev1.EnvVar{Name: "METRICS_TTL", Value: cr.Spec.MetricsTTL})
	}
	if cr.Spec.TracesTTL != "" {
		env = append(env, corev1.EnvVar{Name: "TRACES_TTL", Value: cr.Spec.TracesTTL})
	}
	if cr.Spec.LogsTTL != "" {
		env = append(env, corev1.EnvVar{Name: "LOGS_TTL", Value: cr.Spec.LogsTTL})
	}
	if cr.Spec.ProfilesTTL != "" {
		env = append(env, corev1.EnvVar{Name: "PROFILES_TTL", Value: cr.Spec.ProfilesTTL})
	}
	if cr.Spec.AuthAnonymousRole != "" {
		env = append(env, corev1.EnvVar{Name: "AUTH_ANONYMOUS_ROLE", Value: cr.Spec.AuthAnonymousRole})
	}

	if cr.Spec.AuthBootstrapAdminPassword != "" || cr.Spec.AuthBootstrapAdminPasswordSecret != nil {
		env = append(env, envVarFromSecret("AUTH_BOOTSTRAP_ADMIN_PASSWORD", cr.Spec.AuthBootstrapAdminPasswordSecret, cr.Spec.AuthBootstrapAdminPassword))
	}

	image := r.getAppImage(cr, AppCorootCE)
	if ee := cr.Spec.EnterpriseEdition; ee != nil {
		image = r.getAppImage(cr, AppCorootEE)
		env = append(env, envVarFromSecret("LICENSE_KEY", ee.LicenseKeySecret, ee.LicenseKey))
	}

	if ep := cr.Spec.ExternalPrometheus; ep != nil {
		env = append(env,
			corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_URL", Value: ep.URL},
		)
		if ep.TLSSkipVerify {
			env = append(env, corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_TLS_SKIP_VERIFY", Value: "true"})
		}
		if customHeaders := ep.CustomHeaders; len(customHeaders) > 0 {
			var headers []string
			for name, value := range customHeaders {
				headers = append(headers, fmt.Sprintf("%s=%s", name, value))
			}
			env = append(env, corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_CUSTOM_HEADERS", Value: strings.Join(headers, "\n")})
		}
		if basicAuth := ep.BasicAuth; basicAuth != nil {
			env = append(env, corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_USER", Value: basicAuth.Username})
			env = append(env, envVarFromSecret("GLOBAL_PROMETHEUS_PASSWORD", basicAuth.PasswordSecret, basicAuth.Password))
		}
		if ep.RemoteWriteUrl != "" {
			env = append(env, corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_REMOTE_WRITE_URL", Value: ep.RemoteWriteUrl})
		}
	} else {
		if cr.Spec.StoreMetricsInClickhouse {
			env = append(env, corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_USE_CLICKHOUSE", Value: "true"})
		} else {
			env = append(env,
				corev1.EnvVar{Name: "GLOBAL_PROMETHEUS_URL", Value: fmt.Sprintf("http://%s-prometheus.%s:9090", cr.Name, cr.Namespace)},
			)
		}
	}

	if ec := cr.Spec.ExternalClickhouse; ec != nil {
		env = append(env,
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_ADDRESS", Value: ec.Address},
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_USER", Value: ec.User},
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_INITIAL_DATABASE", Value: ec.Database},
		)
		env = append(env, envVarFromSecret("GLOBAL_CLICKHOUSE_PASSWORD", ec.PasswordSecret, ec.Password))
		if ec.TLSEnabled {
			env = append(env, corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_TLS_ENABLED", Value: "true"})
			if ec.TLSSkipVerify {
				env = append(env, corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_TLS_SKIP_VERIFY", Value: "true"})
			}
		}
	} else {
		env = append(env,
			corev1.EnvVar{
				Name:  "GLOBAL_CLICKHOUSE_ADDRESS",
				Value: fmt.Sprintf("%s-clickhouse.%s:9000", cr.Name, cr.Namespace),
			},
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_USER", Value: "default"},
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_PASSWORD", ValueFrom: &corev1.EnvVarSource{SecretKeyRef: clickhousePasswordSecret(cr)}},
			corev1.EnvVar{Name: "GLOBAL_CLICKHOUSE_INITIAL_DATABASE", Value: "default"},
		)
	}

	if p := cr.Spec.Postgres; p != nil {
		env = append(env, envVarFromSecret("PG_PASSWORD", p.PasswordSecret, p.Password))
		env = append(env, corev1.EnvVar{Name: "PG_CONNECTION_STRING", Value: postgresConnectionString(*p, "PG_PASSWORD")})
	}

	if cr.Spec.Ingress != nil && cr.Spec.Ingress.Path != "" {
		env = append(env, corev1.EnvVar{Name: "URL_BASE_PATH", Value: cr.Spec.Ingress.Path})
	}

	env = append(env, configEnvs.List()...)

	env = mergeEnvVars(env, cr.Spec.Env)

	podAnnotations := cr.Spec.PodAnnotations
	if podAnnotations == nil {
		podAnnotations = map[string]string{}
	}
	podAnnotations["checksum/config"] = configHash

	replicas := int32(cr.Spec.Replicas)
	if replicas <= 0 {
		replicas = 1
	}

	probe := &corev1.Probe{
		ProbeHandler: corev1.ProbeHandler{
			HTTPGet: &corev1.HTTPGetAction{Path: "/health", Port: intstr.FromString("http")},
		},
	}
	if cr.Spec.HTTPDisabled && cr.Spec.Service.HTTPSPort != 0 {
		probe.HTTPGet.Port = intstr.FromString("https")
		probe.HTTPGet.Scheme = corev1.URISchemeHTTPS
	}

	ss.Spec = appsv1.StatefulSetSpec{
		Selector: &metav1.LabelSelector{
			MatchLabels: ls,
		},
		Replicas: &replicas,
		VolumeClaimTemplates: []corev1.PersistentVolumeClaim{{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "data",
				Namespace: cr.Namespace,
			},
			Spec: r.corootPVCs(cr)[0].Spec,
		}},
		Template: corev1.PodTemplateSpec{
			ObjectMeta: metav1.ObjectMeta{
				Labels:      ls,
				Annotations: podAnnotations,
			},
			Spec: corev1.PodSpec{
				ServiceAccountName: cr.Name + "-coroot",
				SecurityContext:    nonRootSecurityContext,
				NodeSelector:       cr.Spec.NodeSelector,
				Affinity:           cr.Spec.Affinity,
				Tolerations:        cr.Spec.Tolerations,
				ImagePullSecrets:   image.PullSecrets,
				Containers: []corev1.Container{
					{
						Image:           image.Name,
						ImagePullPolicy: image.PullPolicy,
						Name:            "coroot",
						Args: []string{
							"--config=/config/config.yaml",
							"--data-dir=/data",
						},
						Env:             env,
						Ports:           ports,
						VolumeMounts:    volumeMounts,
						Resources:       cr.Spec.Resources,
						ReadinessProbe:  probe,
						SecurityContext: cr.Spec.SecurityContext,
					},
				},
				Volumes: volumes,
			},
		},
	}

	return ss
}

func (r *CorootReconciler) corootConfigMap(ctx context.Context, cr *corootv1.Coroot) (*corev1.ConfigMap, string) {
	ls := Labels(cr, "coroot")
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      cr.Name + "-coroot",
			Namespace: cr.Namespace,
			Labels:    ls,
		},
		BinaryData: map[string][]byte{},
	}

	type TLS struct {
		CertFile string `json:"certFile"`
		KeyFile  string `json:"keyFile"`
	}

	type Auth struct {
		ServiceAccounts []corootv1.ServiceAccountSpec `json:"serviceAccounts,omitempty"`
	}

	type Config struct {
		ListenAddress              string                    `json:"listen_address,omitempty"`
		HTTPSListenAddress         string                    `json:"https_listen_address,omitempty"`
		HTTPDisabled               bool                      `json:"http_disabled,omitempty"`
		DisableBuiltinAlerts       bool                      `json:"disableBuiltinAlerts,omitempty"`
		DisableCloudPricingUpdates bool                      `json:"disableCloudPricingUpdates,omitempty"`
		Auth                       *Auth                     `json:"auth,omitempty"`
		Projects                   []corootv1.ProjectSpec    `json:"projects,omitempty"`
		SSO                        *corootv1.SSOSpec         `json:"sso,omitempty"`
		AI                         *corootv1.AISpec          `json:"ai,omitempty"`
		CorootCloud                *corootv1.CorootCloudSpec `json:"corootCloud,omitempty"`
		TLS                        *TLS                      `json:"tls,omitempty"`
	}

	var cfg = Config{
		DisableBuiltinAlerts:       cr.Spec.DisableBuiltinAlerts,
		DisableCloudPricingUpdates: cr.Spec.DisableCloudPricingUpdates,
		Projects:                   cr.Spec.Projects,
		SSO:                        cr.Spec.SSO,
		AI:                         cr.Spec.AI,
		CorootCloud:                cr.Spec.CorootCloud,
	}
	if len(cr.Spec.ServiceAccounts) > 0 {
		cfg.Auth = &Auth{ServiceAccounts: cr.Spec.ServiceAccounts}
	}
	if cr.Spec.HTTPDisabled {
		cfg.HTTPDisabled = true
	} else {
		cfg.ListenAddress = ":8080"
	}
	if cr.Spec.Service.HTTPSPort != 0 {
		cfg.HTTPSListenAddress = cmp.Or(cr.Spec.HTTPSListen, ":8443")
	}
	if cr.Spec.TLS != nil {
		cfg.TLS = &TLS{
			CertFile: "/config/tls/tls.crt",
			KeyFile:  "/config/tls/tls.key",
		}
	}

	data, err := yaml.Marshal(cfg)
	if err != nil {
		log.FromContext(ctx).Error(err, "Failed to marshal coroot config")
	}
	cm.BinaryData["config.yaml"] = data
	hash := sha256.New()
	hash.Write(data)
	return cm, hex.EncodeToString(hash.Sum(nil))
}
