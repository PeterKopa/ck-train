Feature: Troubleshoot a broken container image

  @paired-playability
  Scenario Outline: Diagnose and repair the portal image through <channel>
    Given I started challenge "broken-image" through "<channel>"
    And only these checks pass after Start:
      | check ID          |
      | deployment-exists |
    When I run these kubectl commands:
      | command |
      | kubectl get deployment web -n {{namespace}} --output='custom-columns=IMAGE:.spec.template.spec.containers[0].image' |
      | kubectl patch deployment web -n {{namespace}} --type=json -p='[{"op":"replace","path":"/spec/template/spec/containers/0/image","value":"nginx:1.27"}]' |
    Then verification eventually passes all challenge checks

    Examples:
      | channel |
      | CLI     |
      | GUI     |
